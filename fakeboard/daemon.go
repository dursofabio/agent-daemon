package fakeboard

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"slices"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/dursofabio/agent-daemon/arp"
)

// ---- pairing and tokens (README §4) ----

func (s *Server) handlePairExchange(w http.ResponseWriter, r *http.Request) {
	if herr := requireDaemonHeaders(r); herr != nil {
		writeErr(w, herr)
		return
	}
	var req arp.PairExchangeRequest
	if herr := decode(r, &req); herr != nil {
		writeErr(w, herr)
		return
	}
	if n := len(req.CodeVerifier); n < 43 || n > 128 {
		writeErr(w, errBadRequest("code_verifier must be 43..128 characters"))
		return
	}
	if req.DaemonID == "" || req.Code == "" {
		writeErr(w, errBadRequest("code and daemon_id are required"))
		return
	}
	if utf8.RuneCountInString(req.DeviceName) > 120 {
		writeErr(w, errBadRequest("device_name too long"))
		return
	}
	s.mu.Lock()
	pc, ok := s.pairCodes[req.Code]
	delete(s.pairCodes, req.Code) // one use only, even if the verifier is wrong
	now := s.now()
	if !ok || !now.Before(pc.expiresAt) {
		s.mu.Unlock()
		writeErr(w, errBadRequest("unknown, used or expired pairing code"))
		return
	}
	if pc.challenge != "" {
		sum := sha256.Sum256([]byte(req.CodeVerifier))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != pc.challenge {
			s.mu.Unlock()
			writeErr(w, errBadRequest("code_verifier does not match the code challenge"))
			return
		}
	}
	// README §4.1: a daemon_id belongs to exactly one user per server.
	if owner, owned := s.owners[req.DaemonID]; owned && owner != pc.user {
		s.mu.Unlock()
		writeErr(w, errForbidden("daemon_id belongs to another user"))
		return
	}
	tok := s.issueDeviceTokenLocked(pc.user, req.DaemonID)
	exp := s.deviceTokens[hashToken(tok)].expiresAt
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, arp.DeviceToken{Value: tok, ExpiresAt: arp.NewTime(exp)})
}

const renewWindow = 7 * 24 * time.Hour

// handleRenew extends the token to +90 days when less than 7 days remain
// (README §4.3). v1 never rotates the value: the answer carries only
// expires_at.
func (s *Server) handleRenew(w http.ResponseWriter, _ *http.Request, who ctxDaemon) {
	s.mu.Lock()
	dt := s.deviceTokens[who.token]
	now := s.now()
	if dt.expiresAt.Sub(now) < renewWindow {
		dt.expiresAt = now.Add(deviceTokenTTL)
	}
	exp := dt.expiresAt
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, arp.DeviceToken{ExpiresAt: arp.NewTime(exp)})
}

func (s *Server) handleRevoke(w http.ResponseWriter, _ *http.Request, who ctxDaemon) {
	s.mu.Lock()
	s.deviceTokens[who.token].revoked = true
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// ---- register, heartbeat, recover-orphans, deregister (README §6.1, §6.2) ----

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	var req arp.RegisterRequest
	if herr := decode(r, &req); herr != nil {
		writeErr(w, herr)
		return
	}
	if req.DaemonID != who.daemonID {
		writeErr(w, errForbidden("daemon_id does not match the device token"))
		return
	}
	for _, rr := range req.Runtimes {
		if rr.Provider == "" {
			writeErr(w, errBadRequest("runtime provider is required"))
			return
		}
		if rr.Status != arp.RuntimeAvailable && rr.Status != arp.RuntimeUnavailable {
			writeErr(w, errBadRequest("invalid runtime status"))
			return
		}
	}
	var n notifier
	s.mu.Lock()
	now := s.now()
	d := s.daemons[who.daemonID]
	if d == nil {
		d = &daemon{id: who.daemonID}
		s.daemons[d.id] = d
	}
	d.registered = true
	d.deviceName = req.DeviceName
	d.capabilities = parseCaps(r)
	d.client = r.Header.Get(arp.HeaderClient)

	reported := map[string]bool{}
	resp := arp.RegisterResponse{ServerCapabilities: slices.Clone(s.caps), Config: s.cfg}
	resp.Daemon.ID = d.id
	for _, rr := range req.Runtimes {
		rt := s.runtimeForLocked(d.id, rr.Provider) // upsert on (daemon_id, provider)
		rt.version = rr.Version
		rt.status = rr.Status
		rt.unavailableReason = rr.UnavailableReason
		rt.lastSeen = now
		rt.deregistered = false
		reported[rt.id] = true
		resp.Runtimes = append(resp.Runtimes, arp.RegisteredRuntime{
			ID: rt.id, Provider: rt.provider, Status: rt.status, UnavailableReason: rt.unavailableReason,
		})
	}
	for _, rt := range s.runtimes {
		if rt.daemonID == d.id && !reported[rt.id] {
			rt.status = arp.RuntimeUnavailable
		}
	}
	// README §6.2: refresh_runtimes is satisfied by this register.
	s.dropCommandsLocked(d.id, func(c arp.Command) bool { return c.Type == arp.CmdRefreshRuntimes })
	s.clearSatisfiedCommandsLocked(d.id, d.client)
	s.promoteLocked(now, &n)
	s.mu.Unlock()
	n.flush(s)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) registeredLocked(daemonID string) *httpError {
	if d := s.daemons[daemonID]; d == nil || !d.registered {
		return errNotFound("daemon not registered")
	}
	return nil
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	var req arp.HeartbeatRequest
	if herr := decode(r, &req); herr != nil {
		writeErr(w, herr)
		return
	}
	var n notifier
	s.mu.Lock()
	if herr := s.registeredLocked(who.daemonID); herr != nil {
		s.mu.Unlock()
		writeErr(w, herr)
		return
	}
	for _, hr := range req.Runtimes {
		rt, ok := s.runtimes[hr.ID]
		if !ok || rt.daemonID != who.daemonID {
			s.mu.Unlock()
			writeErr(w, errNotOwned("runtime "+hr.ID+" does not belong to this daemon"))
			return
		}
	}
	now := s.now()
	for _, hr := range req.Runtimes {
		rt := s.runtimes[hr.ID]
		if hr.Status == arp.RuntimeAvailable || hr.Status == arp.RuntimeUnavailable {
			rt.status = hr.Status
		}
		rt.lastSeen = now
		rt.deregistered = false
	}
	d := s.daemons[who.daemonID]
	d.capabilities = parseCaps(r)
	d.client = r.Header.Get(arp.HeaderClient)
	s.forgottenRunsLocked(who.daemonID, req.ActiveRunIDs, &n)
	// README §6.2: commands are level-triggered and repeated until their
	// condition clears, so a lost response loses nothing.
	s.clearSatisfiedCommandsLocked(who.daemonID, d.client)
	cmds := slices.Clone(s.commands[who.daemonID])
	if cmds == nil {
		cmds = []arp.Command{}
	}
	// An active run the server considers terminal → stop_run, for as long as
	// the daemon lists it.
	for _, id := range req.ActiveRunIDs {
		if run, ok := s.runs[id]; ok && run.Status.Terminal() && s.daemonOfLocked(run) == who.daemonID {
			cmds = append(cmds, arp.Command{Type: arp.CmdStopRun, RunID: id})
		}
	}
	s.promoteLocked(now, &n)
	s.mu.Unlock()
	n.flush(s)
	writeJSON(w, http.StatusOK, arp.HeartbeatResponse{
		ServerTime:         arp.NewTime(now),
		ServerCapabilities: slices.Clone(s.caps),
		Commands:           cmds,
	})
}

// forgottenRunsLocked fails (runtime_recovery) every running run of daemonID
// missing from active_run_ids in 2 consecutive heartbeats received after its
// start (README §6.2, lesson 33). A run with cancel_requested is cancelled
// instead, so that a cancelled run never comes back as a retry.
func (s *Server) forgottenRunsLocked(daemonID string, activeIDs []string, n *notifier) {
	for _, r := range slices.Clone(s.runOrder) {
		if r.Status != arp.StatusRunning || s.daemonOfLocked(r) != daemonID {
			continue
		}
		if slices.Contains(activeIDs, r.ID) {
			r.missedBeats = 0
			continue
		}
		r.missedBeats++
		switch {
		case r.missedBeats < 2:
		case r.CancelRequested:
			s.finishLocked(r, arp.StatusCancelled, n)
		default:
			s.serverFailLocked(r, arp.FailRuntimeRecovery, "run missing from active_run_ids in 2 consecutive heartbeats", n)
		}
	}
}

// handleRecoverOrphans fails (runtime_recovery) the dispatched and running
// runs of the daemon, except pending_terminal_run_ids (README §6.1).
func (s *Server) handleRecoverOrphans(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	var req arp.RecoverOrphansRequest
	if herr := decode(r, &req); herr != nil {
		writeErr(w, herr)
		return
	}
	var n notifier
	s.mu.Lock()
	if herr := s.registeredLocked(who.daemonID); herr != nil {
		s.mu.Unlock()
		writeErr(w, herr)
		return
	}
	resp := arp.RecoverOrphansResponse{}
	for _, run := range slices.Clone(s.runOrder) {
		rt := s.runtimes[run.RuntimeID]
		if rt == nil || rt.daemonID != who.daemonID || !active(run.Status) || slices.Contains(req.PendingTerminalRunIDs, run.ID) {
			continue
		}
		s.serverFailLocked(run, arp.FailRuntimeRecovery, "daemon restarted", &n)
		resp.RecoveredRunIDs = append(resp.RecoveredRunIDs, run.ID)
	}
	s.mu.Unlock()
	n.flush(s)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeregister(w http.ResponseWriter, _ *http.Request, who ctxDaemon) {
	s.mu.Lock()
	for _, rt := range s.runtimes {
		if rt.daemonID == who.daemonID {
			rt.deregistered = true
		}
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// ---- claim (README §6.3) ----

func (s *Server) handleClaim(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	var req arp.ClaimRequest
	if herr := decode(r, &req); herr != nil {
		writeErr(w, herr)
		return
	}
	if req.MaxRuns < 0 || req.MaxRuns > arp.MaxClaimRuns {
		writeErr(w, errBadRequest("max_runs must be 0..32"))
		return
	}
	var n notifier
	s.mu.Lock()
	if herr := s.registeredLocked(who.daemonID); herr != nil {
		s.mu.Unlock()
		writeErr(w, herr)
		return
	}
	allowed := map[string]bool{}
	for _, id := range req.RuntimeIDs {
		rt, ok := s.runtimes[id]
		if !ok || rt.daemonID != who.daemonID {
			s.mu.Unlock()
			writeErr(w, errNotOwned("runtime "+id+" does not belong to this daemon"))
			return
		}
		allowed[id] = true
	}
	if len(req.RuntimeIDs) == 0 {
		for _, rt := range s.runtimes {
			if rt.daemonID == who.daemonID {
				allowed[rt.id] = true
			}
		}
	}
	now := s.now()
	s.promoteLocked(now, &n)
	resp := arp.ClaimResponse{NextPollAfterMs: s.cfg.ClaimPollS * 1000}
	for _, run := range s.claimLocked(who.daemonID, allowed, req.MaxRuns, now) {
		resp.Runs = append(resp.Runs, s.assignmentLocked(run))
	}
	s.mu.Unlock()
	n.flush(s)
	writeJSON(w, http.StatusOK, resp)
}

// claimLocked picks up to limit queued runs, by priority (higher first) then
// age, honouring every condition of README §6.3, and dispatches them. The
// single server mutex is the per-agent critical section.
func (s *Server) claimLocked(daemonID string, allowed map[string]bool, limit int, now time.Time) []*run {
	if limit <= 0 {
		return nil
	}
	var cands []*run
	for _, r := range s.runOrder {
		if r.Status == arp.StatusQueued && allowed[r.RuntimeID] {
			cands = append(cands, r)
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].Priority != cands[j].Priority {
			return cands[i].Priority > cands[j].Priority
		}
		return cands[i].createdSeq < cands[j].createdSeq
	})
	daemonActive := s.countActiveLocked(func(r *run) bool { return s.daemonOfLocked(r) == daemonID })
	var out []*run
	for _, r := range cands {
		if len(out) >= limit || daemonActive >= s.cfg.MaxConcurrentRuns {
			break
		}
		if !s.claimableLocked(r, now) {
			continue
		}
		// Dispatch token and run token are created together (step 4).
		r.Status = arp.StatusDispatched
		r.DispatchToken = newSecret("dsp_")
		r.dispatchedAt = now
		r.lastContact = now
		r.leaseExp = time.Time{}
		r.tokenRevoked = false
		r.missedBeats = 0
		r.CancelRequested = false
		tok := newSecret(arp.RunTokenPrefix)
		r.RunToken = tok
		r.runTokenHash = hashToken(tok)
		r.runTokenExp = now.Add(time.Duration(s.cfg.RunTokenMaxTTLS) * time.Second)
		s.runTokens[r.runTokenHash] = &runToken{runID: r.ID, expiresAt: r.runTokenExp}
		daemonActive++
		out = append(out, r)
		s.log.Debug("run dispatched", "run", r.ID, "daemon", daemonID)
	}
	return out
}

func (s *Server) assignmentLocked(r *run) arp.RunAssignment {
	a := s.agents[r.AgentID]
	brief := a.spec.Brief
	sum := sha256.Sum256([]byte(brief))
	ws := r.Workspace
	ws.Repos = slices.Clone(ws.Repos)
	var resume *arp.Resume
	if r.Resume != nil {
		res := *r.Resume
		resume = &res
	}
	return arp.RunAssignment{
		Run: arp.AssignedRun{ID: r.ID, Attempt: r.Attempt, DispatchToken: r.DispatchToken, Subject: r.Subject},
		RunToken: arp.RunToken{
			Value:     r.RunToken,
			ExpiresAt: arp.NewTime(r.runTokenExp),
		},
		Agent: arp.Agent{
			ID: a.id, Provider: a.spec.Provider, Model: a.spec.Model, Effort: a.spec.Effort,
			CustomArgs: slices.Clone(a.spec.CustomArgs), Env: a.spec.Env,
		},
		Prompt:     r.Prompt,
		Brief:      arp.Brief{Content: brief, SHA256: hex.EncodeToString(sum[:])},
		Skills:     slices.Clone(a.spec.Skills),
		MCPServers: slices.Clone(a.spec.MCPServers),
		Workspace:  ws,
		Resume:     resume,
		Limits:     r.limits,
		Policy:     a.spec.Policy,
	}
}
