package fakeboard

import (
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dursofabio/agent-daemon/arp"
)

// runLocked returns the run addressed by the path if it belongs to the
// calling daemon. A run of another daemon is reported as not found: answering
// 403 runtime_not_owned would make the daemon re-register for nothing.
func (s *Server) runLocked(r *http.Request, who ctxDaemon) (*run, *httpError) {
	run, ok := s.runs[r.PathValue("runID")]
	if !ok {
		return nil, errNotFound("unknown run")
	}
	if rt := s.runtimes[run.RuntimeID]; rt == nil || rt.daemonID != who.daemonID {
		return nil, errNotFound("unknown run")
	}
	return run, nil
}

// fenced checks the dispatch token of a terminal call (complete, fail,
// cancel-ack) against the current assignment (README §1.3). It is checked
// before anything else, so that a redelivered assignment never gets a 200,
// not even already_terminal. The token of a run failed by the server still
// passes here, so that its terminal calls get 200 already_terminal.
func fenced(run *run, token string) *httpError {
	if run.DispatchToken == "" || token != run.DispatchToken {
		return errStale()
	}
	return nil
}

// fencedLive is fenced for the non-terminal calls (prepare-lease, start,
// events, usage, session): the token of a run failed by the server gets
// 409 stale_dispatch (README §6.4).
func fencedLive(run *run, token string) *httpError {
	if herr := fenced(run, token); herr != nil {
		return herr
	}
	if run.tokenRevoked {
		return errStale()
	}
	return nil
}

// lateOK reports whether events, usage and the like are still accepted:
// always while the run is active, and for late_event_grace_s after the
// terminal outcome (README §11).
func (s *Server) lateOK(run *run, now time.Time) *httpError {
	switch {
	case active(run.Status):
		return nil
	case run.Status.Terminal() && now.Sub(run.finishedAt) <= time.Duration(s.cfg.LateEventGraceS)*time.Second:
		return nil
	case run.Status.Terminal():
		return errTransition("run is terminal and late_event_grace_s has passed")
	}
	return errTransition("run is " + string(run.Status))
}

// withRun decodes body into req (if non-nil), loads the run under the lock,
// calls fn and writes either its error or its result.
func withRun[T any](s *Server, w http.ResponseWriter, r *http.Request, who ctxDaemon, req *T,
	fn func(run *run, req *T, now time.Time, n *notifier) (status int, body any, err *httpError),
) {
	if req != nil {
		if herr := decode(r, req); herr != nil {
			writeErr(w, herr)
			return
		}
	}
	var n notifier
	s.mu.Lock()
	run, herr := s.runLocked(r, who)
	var (
		status int
		body   any
	)
	if herr == nil {
		status, body, herr = fn(run, req, s.now(), &n)
	}
	s.mu.Unlock()
	n.flush(s)
	switch {
	case herr != nil:
		writeErr(w, herr)
	case body == nil:
		w.WriteHeader(status)
	default:
		writeJSON(w, status, body)
	}
}

// ---- prepare, start, status (README §6.4) ----

func (s *Server) handlePrepareLease(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	withRun(s, w, r, who, &arp.FencedRequest{}, func(run *run, req *arp.FencedRequest, now time.Time, _ *notifier) (int, any, *httpError) {
		if herr := fencedLive(run, req.DispatchToken); herr != nil {
			return 0, nil, herr
		}
		if run.Status != arp.StatusDispatched {
			return 0, nil, errTransition("prepare lease only while dispatched")
		}
		run.lastContact = now
		run.leaseExp = now.Add(time.Duration(s.cfg.PrepareLeaseS) * time.Second)
		return http.StatusOK, arp.PrepareLeaseResponse{LeaseExpiresAt: arp.NewTime(run.leaseExp)}, nil
	})
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	caps := parseCaps(r)
	withRun(s, w, r, who, &arp.StartRequest{}, func(run *run, req *arp.StartRequest, now time.Time, _ *notifier) (int, any, *httpError) {
		if herr := fencedLive(run, req.DispatchToken); herr != nil {
			return 0, nil, herr
		}
		rt, ok := s.runtimes[req.RuntimeID]
		if !ok || rt.daemonID != who.daemonID {
			return 0, nil, errNotOwned("runtime " + req.RuntimeID + " does not belong to this daemon")
		}
		if req.RuntimeID != run.RuntimeID {
			return 0, nil, errBadRequest("runtime_id is not the runtime of this run")
		}
		switch run.Status {
		case arp.StatusRunning: // repeated start after a lost response
			return http.StatusOK, arp.StatusResponse{Status: run.Status, CancelRequested: run.CancelRequested}, nil
		case arp.StatusDispatched:
		default:
			return 0, nil, errTransition("start only from dispatched, run is " + string(run.Status))
		}
		// README §10: capabilities are read again at start; fail closed.
		all := append(slices.Clone(caps), req.Capabilities...)
		need := []string{arp.CapV1, "workspace." + string(run.Workspace.Mode)}
		if s.agents[run.AgentID].spec.Policy != nil {
			need = append(need, arp.CapPolicyEnforce)
		}
		for _, c := range need {
			if !slices.Contains(all, c) {
				return 0, nil, &httpError{http.StatusUnprocessableEntity, arp.CodeCapabilityRequired, "missing capability " + c}
			}
		}
		run.Status = arp.StatusRunning
		run.lastContact = now
		run.missedBeats = 0
		return http.StatusOK, arp.StatusResponse{Status: run.Status, CancelRequested: run.CancelRequested}, nil
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	withRun[struct{}](s, w, r, who, nil, func(run *run, _ *struct{}, _ time.Time, _ *notifier) (int, any, *httpError) {
		return http.StatusOK, arp.StatusResponse{Status: run.Status, CancelRequested: run.CancelRequested}, nil
	})
}

// ---- events, usage, session (README §8) ----

var eventTypes = []arp.EventType{
	arp.EventText, arp.EventThinking, arp.EventToolStart, arp.EventToolEnd, arp.EventStatus,
	arp.EventPermission, arp.EventLog, arp.EventError, arp.EventTurnEnd,
}

const atTolerance = 10 * time.Minute

func (s *Server) handlePostEvents(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	body, err := io.ReadAll(io.LimitReader(r.Body, arp.MaxEventBatchBytes+1))
	if err != nil {
		writeErr(w, errBadRequest("cannot read body"))
		return
	}
	if len(body) > arp.MaxEventBatchBytes {
		writeErr(w, errBadRequest("batch larger than 1 MiB"))
		return
	}
	var req arp.EventsRequest
	if herr := decodeBytes(body, &req); herr != nil {
		writeErr(w, herr)
		return
	}
	if len(req.Events) > arp.MaxEventsPerBatch {
		writeErr(w, errBadRequest("more than 500 events in a batch"))
		return
	}
	for _, e := range req.Events {
		switch {
		case e.Seq < 1:
			writeErr(w, errBadRequest("seq must be >= 1"))
			return
		case len(e.Content) > arp.MaxEventFieldBytes || len(e.Output) > arp.MaxEventFieldBytes ||
			len(e.Message) > arp.MaxEventFieldBytes || len(e.Detail) > arp.MaxEventFieldBytes:
			writeErr(w, errBadRequest("content, output, message or detail larger than 64 KiB"))
			return
		}
	}
	rawOK := slices.Contains(s.caps, arp.CapEventsRaw)
	withRun[struct{}](s, w, r, who, nil, func(run *run, _ *struct{}, now time.Time, _ *notifier) (int, any, *httpError) {
		if herr := fencedLive(run, req.DispatchToken); herr != nil {
			return 0, nil, herr
		}
		if herr := s.lateOK(run, now); herr != nil {
			return 0, nil, herr
		}
		// README §8: a missing or implausible "at" makes the server use the
		// receipt time for the whole batch.
		useNow := false
		for _, e := range req.Events {
			if !slices.Contains(eventTypes, e.Type) {
				continue
			}
			if e.At.IsZero() || e.At.Sub(now) > atTolerance || now.Sub(e.At.Time) > atTolerance {
				useNow = true
			}
		}
		var resp arp.EventsResponse
		for _, e := range req.Events {
			if _, dup := run.events[e.Seq]; dup {
				resp.Duplicates++
				continue
			}
			// README §10: unknown event types are discarded without error
			// and counted as accepted.
			if !slices.Contains(eventTypes, e.Type) {
				resp.Accepted++
				continue
			}
			if useNow {
				e.At = arp.NewTime(now)
			}
			if !rawOK {
				e.Raw = nil
			}
			run.events[e.Seq] = e
			resp.Accepted++
		}
		return http.StatusOK, resp, nil
	})
}

func (s *Server) handleGetEvents(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	q := r.URL.Query()
	after, limit := int64(0), 500
	if v := q.Get("after_seq"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeErr(w, errBadRequest("invalid after_seq"))
			return
		}
		after = n
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			writeErr(w, errBadRequest("limit must be 1..1000"))
			return
		}
		limit = n
	}
	withRun[struct{}](s, w, r, who, nil, func(run *run, _ *struct{}, _ time.Time, _ *notifier) (int, any, *httpError) {
		page := arp.EventsPage{}
		for _, e := range run.sortedEvents() {
			if e.Seq <= after {
				continue
			}
			if len(page.Events) == limit {
				last := page.Events[len(page.Events)-1].Seq
				page.NextAfterSeq = &last
				break
			}
			page.Events = append(page.Events, e)
		}
		return http.StatusOK, page, nil
	})
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	withRun(s, w, r, who, &arp.UsageRequest{}, func(run *run, req *arp.UsageRequest, now time.Time, _ *notifier) (int, any, *httpError) {
		for _, u := range req.Usage {
			if u.Provider == "" || u.Model == "" || u.Input < 0 || u.Output < 0 || u.CacheRead < 0 || u.CacheWrite < 0 {
				return 0, nil, errBadRequest("invalid usage entry")
			}
		}
		if herr := fencedLive(run, req.DispatchToken); herr != nil {
			return 0, nil, herr
		}
		if herr := s.lateOK(run, now); herr != nil {
			return 0, nil, herr
		}
		// Cumulative snapshots overwrite per (run, provider, model).
		for _, u := range req.Usage {
			i := slices.IndexFunc(run.usage, func(o arp.Usage) bool { return o.Provider == u.Provider && o.Model == u.Model })
			if i >= 0 {
				run.usage[i] = u
			} else {
				run.usage = append(run.usage, u)
			}
		}
		return http.StatusNoContent, nil, nil
	})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	withRun(s, w, r, who, &arp.SessionRequest{}, func(run *run, req *arp.SessionRequest, _ time.Time, _ *notifier) (int, any, *httpError) {
		if req.SessionID == "" {
			return 0, nil, errBadRequest("session_id is required")
		}
		if herr := fencedLive(run, req.DispatchToken); herr != nil {
			return 0, nil, herr
		}
		if !active(run.Status) {
			if run.SessionID == req.SessionID {
				return http.StatusNoContent, nil, nil
			}
			return 0, nil, errTransition("session can only change while the run is active")
		}
		run.SessionID = req.SessionID
		return http.StatusNoContent, nil, nil
	})
}

// ---- outcomes (README §5, §11) ----

func alreadyTerminal(run *run) (int, any, *httpError) {
	return http.StatusOK, arp.TerminalState{Status: run.Status, AlreadyTerminal: true}, nil
}

func setContinuity(run *run, sessionID, branch *string) {
	if sessionID != nil && *sessionID != "" {
		run.SessionID = *sessionID
	}
	if branch != nil && *branch != "" {
		run.Branch = *branch
	}
}

func (s *Server) handleComplete(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	withRun(s, w, r, who, &arp.CompleteRequest{}, func(run *run, req *arp.CompleteRequest, _ time.Time, n *notifier) (int, any, *httpError) {
		if herr := fenced(run, req.DispatchToken); herr != nil {
			return 0, nil, herr
		}
		if run.Status.Terminal() {
			return alreadyTerminal(run)
		}
		if run.Status != arp.StatusRunning {
			return 0, nil, errTransition("complete only from running, run is " + string(run.Status))
		}
		run.Output = req.Output
		run.Stats = req.Stats
		setContinuity(run, req.SessionID, req.Branch)
		s.finishLocked(run, arp.StatusCompleted, n)
		return http.StatusOK, arp.TerminalState{Status: run.Status}, nil
	})
}

func (s *Server) handleFail(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	withRun(s, w, r, who, &arp.FailRequest{}, func(run *run, req *arp.FailRequest, _ time.Time, n *notifier) (int, any, *httpError) {
		if !validFailureReason(req.FailureReason) {
			return 0, nil, errBadRequest("invalid failure_reason " + strings.TrimSpace(string(req.FailureReason)))
		}
		if utf8.RuneCountInString(req.Message) > arp.MaxFailMessage {
			return 0, nil, errBadRequest("message longer than 4000 characters")
		}
		if herr := fenced(run, req.DispatchToken); herr != nil {
			return 0, nil, herr
		}
		if run.Status.Terminal() {
			return alreadyTerminal(run)
		}
		if !active(run.Status) {
			return 0, nil, errTransition("fail only from dispatched or running")
		}
		setContinuity(run, req.SessionID, req.Branch)
		s.failLocked(run, req.FailureReason, req.Message, req.SessionPoisoned, n)
		return http.StatusOK, arp.TerminalState{Status: run.Status}, nil
	})
}

func (s *Server) handleCancelAck(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	withRun(s, w, r, who, &arp.CancelAckRequest{}, func(run *run, req *arp.CancelAckRequest, _ time.Time, n *notifier) (int, any, *httpError) {
		if herr := fenced(run, req.DispatchToken); herr != nil {
			return 0, nil, herr
		}
		if run.Status.Terminal() {
			return alreadyTerminal(run)
		}
		if run.Status != arp.StatusRunning || !run.CancelRequested {
			return 0, nil, errTransition("cancel-ack only for a running run with cancel_requested")
		}
		setContinuity(run, req.SessionID, req.Branch)
		run.CleanupConfirmed = req.CleanupConfirmed
		s.finishLocked(run, arp.StatusCancelled, n)
		return http.StatusOK, arp.TerminalState{Status: run.Status}, nil
	})
}

// ---- run token introspection (README §7) ----

func (s *Server) handleSelf(w http.ResponseWriter, r *http.Request) {
	tok, ok := bearer(r)
	if !ok || !strings.HasPrefix(tok, arp.RunTokenPrefix) {
		writeProblem(w, http.StatusUnauthorized, arp.CodeTokenInvalid, "run token required")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rt, ok := s.runTokens[hashToken(tok)]
	if !ok {
		// Unknown, or the run is terminal (the token dies with the run).
		writeProblem(w, http.StatusUnauthorized, arp.CodeTokenInvalid, "unknown run token or run terminal")
		return
	}
	if !s.now().Before(rt.expiresAt) {
		writeProblem(w, http.StatusUnauthorized, arp.CodeTokenExpired, "run token expired")
		return
	}
	run := s.runs[rt.runID]
	if run.ID != r.PathValue("runID") {
		writeProblem(w, http.StatusNotFound, arp.CodeNotFound, "run token is for another run")
		return
	}
	writeJSON(w, http.StatusOK, arp.RunSelf{
		RunID: run.ID, AgentID: run.AgentID, Subject: run.Subject, Status: run.Status,
		ExpiresAt: arp.NewTime(rt.expiresAt),
	})
}

// handleSkill: the fake hosts no skill bundles.
func (s *Server) handleSkill(w http.ResponseWriter, _ *http.Request, _ ctxDaemon) {
	writeProblem(w, http.StatusNotFound, arp.CodeNotFound, "unknown skill bundle")
}
