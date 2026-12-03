package fakeboard

import (
	"slices"
	"strings"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
)

// retryable reports whether a failure reason triggers an automatic retry
// (README §5, failure_reason table).
func retryable(reason arp.FailureReason) bool {
	switch reason {
	case arp.FailRuntimeOffline, arp.FailRuntimeRecovery, arp.FailDispatchTimeout, arp.FailProviderNetwork,
		arp.FailAssetUnavailable:
		return true
	}
	return false
}

// poisons reports whether a failure reason discards the provider session
// (README §5, failure_reason table, "discard session" column).
func poisons(reason arp.FailureReason) bool {
	switch reason {
	case arp.FailAgentTimeout, arp.FailContextOverflow, arp.FailRefused, arp.FailResumeRejected:
		return true
	}
	return false
}

func validFailureReason(reason arp.FailureReason) bool {
	switch reason {
	case arp.FailRuntimeOffline, arp.FailRuntimeRecovery, arp.FailDispatchTimeout, arp.FailProviderNetwork,
		arp.FailAgentError, arp.FailAgentTimeout, arp.FailContextOverflow, arp.FailRefused,
		arp.FailResumeRejected, arp.FailWorkspaceError, arp.FailPolicyDenied, arp.FailAssetUnavailable:
		return true
	}
	return false
}

// ContinuityNote is prepended to the prompt of a retry whose parent session
// was poisoned (README §5: a poisoned session restarts from scratch with a
// note in the prompt).
const ContinuityNote = "[Note: the previous attempt of this run failed and its session cannot be resumed. " +
	"Start a new session and check the current state of the workspace before continuing.]\n\n"

// failLocked moves r to failed and schedules a retry when allowed.
func (s *Server) failLocked(r *run, reason arp.FailureReason, msg string, poisoned bool, n *notifier) {
	r.FailureReason = reason
	r.Message = msg
	r.SessionPoisoned = r.SessionPoisoned || poisoned || poisons(reason)
	s.finishLocked(r, arp.StatusFailed, n)
	s.retryLocked(r, n)
}

// serverFailLocked is failLocked for a failure decided by the server
// (sweeper, recover-orphans, forgotten run). It also invalidates the
// dispatch token for non-terminal calls (README §6.4).
func (s *Server) serverFailLocked(r *run, reason arp.FailureReason, msg string, n *notifier) {
	r.tokenRevoked = true
	s.failLocked(r, reason, msg, false, n)
}

// retryLocked creates the retry of a failed run (README §5): a new run with
// attempt+1 and parent_run_id that inherits session and branch when the
// session is not poisoned. runtime_offline retries are deferred until the
// runtime is fresh again (README §11 sweeper).
func (s *Server) retryLocked(parent *run, n *notifier) {
	if !retryable(parent.FailureReason) || parent.Attempt >= parent.maxAttempts {
		return
	}
	a, ok := s.agents[parent.AgentID]
	if !ok {
		return
	}
	s.seq++
	ws := parent.Workspace
	ws.Repos = slices.Clone(ws.Repos)
	if parent.Branch != "" {
		ws.Branch.Name = parent.Branch
	}
	prompt := parent.Prompt
	resume := &arp.Resume{}
	inherited := false
	if parent.SessionPoisoned {
		if !strings.HasPrefix(prompt, ContinuityNote) {
			prompt = ContinuityNote + prompt
		}
	} else if parent.SessionID != "" {
		sid := parent.SessionID
		resume = &arp.Resume{SessionID: &sid, Expected: true}
		inherited = true
	}
	// Committed work is never thrown away (README §11): a reported branch is
	// continued even when the session cannot be resumed.
	ws.Branch.Continue = inherited || parent.Branch != "" || parent.Workspace.Branch.Continue

	r := &run{
		RunState: RunState{
			ID:          newID(),
			AgentID:     a.id,
			RuntimeID:   a.runtimeID,
			ParentRunID: parent.ID,
			Attempt:     parent.Attempt + 1,
			Subject:     parent.Subject,
			Prompt:      prompt,
			Priority:    parent.Priority,
			Workspace:   ws,
			Resume:      resume,
		},
		createdSeq:  s.seq,
		maxAttempts: parent.maxAttempts,
		limits:      parent.limits,
		fireAt:      s.now(),
		events:      map[int64]arp.Event{},
	}
	if inherited {
		r.SessionID = parent.SessionID
	}
	s.runs[r.ID] = r
	s.runOrder = append(s.runOrder, r)
	if parent.FailureReason == arp.FailRuntimeOffline {
		r.Status = arp.StatusDeferred
		s.promoteLocked(s.now(), n)
		return
	}
	r.Status = arp.StatusQueued
	n.queued(s, r)
}

// promoteLocked moves deferred runs whose fire_at has passed and whose
// runtime is fresh to queued (README §5 diagram).
func (s *Server) promoteLocked(now time.Time, n *notifier) {
	for _, r := range s.runOrder {
		if r.Status != arp.StatusDeferred || r.fireAt.After(now) {
			continue
		}
		rt, ok := s.runtimes[r.RuntimeID]
		if !ok || !s.freshLocked(rt, now) {
			continue
		}
		r.Status = arp.StatusQueued
		n.queued(s, r)
	}
}

// Sweep runs one sweeper pass at Now() (README §11 "Sweeper"):
//   - dispatched with a live prepare lease → untouched (lesson 34);
//   - dispatched with a live runtime for dispatch_timeout_s → failed(dispatch_timeout);
//   - dispatched without start or lease renewal for redelivery_after_s → queued,
//     with the dispatch token and the run token revoked (README §6.3);
//   - dispatched/running on a runtime silent for reconnect_grace_s →
//     failed(runtime_offline) + deferred retry;
//   - running with cancel_requested and no cancel-ack for cancel_ack_timeout_s → cancelled;
//   - deferred runs due on a fresh runtime → queued.
//
// A running run whose runtime heartbeats is never closed by the clock.
func (s *Server) Sweep() {
	var n notifier
	s.mu.Lock()
	now := s.now()
	sec := func(v int) time.Duration { return time.Duration(v) * time.Second }
	for _, r := range s.runOrder {
		if !active(r.Status) {
			continue
		}
		rt := s.runtimes[r.RuntimeID]
		alive := rt != nil && s.aliveLocked(rt, now)
		if !alive && rt != nil && !rt.lastSeen.IsZero() && now.Sub(rt.lastSeen) >= sec(s.cfg.ReconnectGraceS) {
			s.serverFailLocked(r, arp.FailRuntimeOffline, "runtime offline beyond reconnect_grace_s", &n)
			continue
		}
		switch r.Status {
		case arp.StatusDispatched:
			switch {
			case now.Before(r.leaseExp):
				// A live prepare lease exempts from dispatch_timeout: the
				// daemon enforces prepare_max_s itself (README §6.4).
			case alive && now.Sub(r.dispatchedAt) >= sec(s.cfg.DispatchTimeoutS):
				s.serverFailLocked(r, arp.FailDispatchTimeout, "run not started within dispatch_timeout_s", &n)
			case now.Sub(r.lastContact) >= sec(s.cfg.RedeliveryAfterS):
				s.redeliverLocked(r, &n)
			}
		case arp.StatusRunning:
			if r.CancelRequested && now.Sub(r.cancelAt) >= sec(s.cfg.CancelAckTimeoutS) {
				s.finishLocked(r, arp.StatusCancelled, &n)
			}
		}
	}
	s.promoteLocked(now, &n)
	s.mu.Unlock()
	n.flush(s)
}

// redeliverLocked puts a dispatched run back in the queue. The old dispatch
// token is cleared, so any call with it gets 409 stale_dispatch; the next
// claim creates a new one.
func (s *Server) redeliverLocked(r *run, n *notifier) {
	r.Status = arp.StatusQueued
	r.DispatchToken = ""
	r.RunToken = ""
	r.leaseExp = time.Time{}
	s.dropRunTokenLocked(r)
	s.log.Debug("run redelivered", "run", r.ID)
	n.queued(s, r)
}
