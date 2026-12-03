package conformance_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/client"
	"github.com/dursofabio/agent-daemon/fakeboard"
	"github.com/dursofabio/agent-daemon/redact"
)

const secret = "sk-live-abcdefghijklmnopqrstuvwxyz0123"

// Happy path: register → recover → claim with reserved slots → prepare-lease
// → start → events, usage and session → final status check + complete.
func TestHappyPath(t *testing.T) {
	ctx := ctxT(t)
	h := newHarness(t)
	c := h.client()
	rtID, _ := h.register(c)
	ob := h.outbox()
	if _, err := c.Recover(ctx, ob); err != nil {
		t.Fatalf("recover: %v", err)
	}
	agentID := h.agent(1)
	runID := h.enqueue(agentID, "s1")

	// Two slots reserved, one run available.
	resp, err := c.Claim(ctx, arp.ClaimRequest{MaxRuns: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Runs) != 1 || resp.NextPollAfterMs != 30000 {
		t.Fatalf("claim: %d runs, next poll %d", len(resp.Runs), resp.NextPollAfterMs)
	}
	a := resp.Runs[0]
	if a.Run.ID != runID || a.Run.Attempt != 1 || a.Run.DispatchToken == "" ||
		!strings.HasPrefix(a.RunToken.Value, arp.RunTokenPrefix) || a.Prompt != "do s1" || a.Brief.Content != "brief" {
		t.Fatalf("assignment: %+v", a)
	}
	if st := h.state(runID).Status; st != arp.StatusDispatched {
		t.Fatalf("after claim: %s", st)
	}
	if _, err := c.PrepareLease(ctx, runID, a.Run.DispatchToken); err != nil {
		t.Fatalf("prepare-lease: %v", err)
	}
	if err := c.Start(ctx, runID, arp.StartRequest{DispatchToken: a.Run.DispatchToken, RuntimeID: rtID}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if st := h.state(runID).Status; st != arp.StatusRunning {
		t.Fatalf("after start: %s", st)
	}

	b := c.NewEventBatcher(client.EventBatcherOptions{RunID: runID, DispatchToken: a.Run.DispatchToken, FlushInterval: 5 * time.Millisecond})
	s := c.NewSnapshotSender(client.SnapshotSenderOptions{RunID: runID, DispatchToken: a.Run.DispatchToken, Interval: 5 * time.Millisecond})

	s.SetSession("sess-1")
	eventually(t, "session pinned before the outcome", func() bool { return h.state(runID).SessionID == "sess-1" })
	b.Add(arp.Event{Type: arp.EventStatus, Code: "session_started"})
	b.Add(arp.Event{Type: arp.EventText, Content: "Hel"})
	b.Add(arp.Event{Type: arp.EventText, Content: "lo"}) // merged with the previous delta
	b.Add(arp.Event{Type: arp.EventToolStart, CallID: "c1", Tool: "Bash",
		Input: json.RawMessage(`{"command":"curl -H 'Authorization: Bearer ` + secret + `' x","env":{"API_KEY":"plain-value-1"}}`)})
	b.Add(arp.Event{Type: arp.EventToolEnd, CallID: "c1", Status: "ok",
		Output: "key " + secret + "\n" + strings.Repeat("x", 70<<10)})
	b.Add(arp.Event{Type: arp.EventTurnEnd, StopReason: "end_turn"})

	s.SetUsage(arp.Usage{Provider: "claude", Model: "m1", Input: 100, Output: 10})
	eventually(t, "first usage snapshot", func() bool {
		u := h.fb.Usage(runID)
		return len(u) == 1 && u[0].Input == 100
	})
	s.SetUsage(arp.Usage{Provider: "claude", Model: "m1", Input: 250, Output: 40, CacheRead: 7})
	eventually(t, "second usage snapshot", func() bool {
		u := h.fb.Usage(runID)
		return len(u) == 1 && u[0].Input == 250
	})
	if err := b.Close(ctx); err != nil {
		t.Fatalf("batcher: %v", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("snapshots: %v", err)
	}
	if b.Dropped() != 0 {
		t.Fatalf("dropped %d events", b.Dropped())
	}

	d, err := c.CompleteRun(ctx, ob, runID, arp.CompleteRequest{
		DispatchToken: a.Run.DispatchToken, Output: "Done.",
		SessionID: strp("sess-1"), Branch: strp("agent/claude/s1"),
		Stats: &arp.Stats{DurationMs: 1200, ToolCalls: 1},
	})
	if err != nil || d.Outcome != client.OutcomeDelivered || d.State.Status != arp.StatusCompleted || d.State.AlreadyTerminal {
		t.Fatalf("complete: %+v %v", d, err)
	}
	if p, _ := ob.Pending(); len(p) != 0 {
		t.Fatalf("outbox still holds %v", p)
	}

	// Lesson 23: the last call before complete is the final status check.
	calls := h.calls()
	if n := len(calls); n < 2 || calls[n-1] != "POST "+arp.PathComplete(runID) || calls[n-2] != "GET "+arp.PathStatus(runID) {
		t.Fatalf("final status check missing: %v", calls[max(0, len(calls)-3):])
	}
	// README §6.4: capabilities travel in the /start body as well.
	for _, r := range h.requests() {
		if r.Method == "POST" && r.Path == arp.PathStart(runID) {
			var sr arp.StartRequest
			_ = json.Unmarshal(r.Body, &sr)
			if !containsAll(strings.Join(sr.Capabilities, " "), arp.CapV1, arp.CapWorkspaceLocalWorktree) ||
				r.Header.Get(arp.HeaderCapabilities) == "" || r.Header.Get(arp.HeaderClient) == "" {
				t.Fatalf("start request: caps %v, headers %v", sr.Capabilities, r.Header)
			}
		}
	}

	st := h.state(runID)
	if st.Status != arp.StatusCompleted || st.Output != "Done." || st.SessionID != "sess-1" ||
		st.Branch != "agent/claude/s1" || st.Stats == nil || st.Stats.ToolCalls != 1 {
		t.Fatalf("final state: %+v", st)
	}
	u := h.fb.Usage(runID)
	if len(u) != 1 || u[0].Input != 250 || u[0].Output != 40 || u[0].CacheRead != 7 {
		t.Fatalf("usage must be overwritten, not summed (lesson 10): %+v", u)
	}

	evs := h.fb.Events(runID)
	if len(evs) != 5 {
		t.Fatalf("events: %d, want 5: %+v", len(evs), evs)
	}
	for i, e := range evs {
		if e.Seq != int64(i+1) || e.At.IsZero() {
			t.Fatalf("event %d: seq %d at %v", i, e.Seq, e.At)
		}
	}
	if evs[1].Type != arp.EventText || evs[1].Content != "Hello" {
		t.Fatalf("text deltas not merged: %+v", evs[1])
	}
	out := evs[3]
	if out.Type != arp.EventToolEnd || !out.OutputTruncated || len(out.Output) > arp.MaxEventFieldBytes || !utf8.ValidString(out.Output) {
		t.Fatalf("tool_end not truncated: truncated=%v len=%d", out.OutputTruncated, len(out.Output))
	}
	stored := mustJSON(t, evs)
	if strings.Contains(stored, secret) || strings.Contains(stored, "plain-value-1") || !strings.Contains(stored, redact.Mask) {
		t.Fatalf("secrets reached the server: %s", stored[:min(len(stored), 600)])
	}
	if n := h.logs.Noisy(); len(n) != 0 {
		t.Fatalf("unexpected warnings: %v", n)
	}
}

// §14 fencing + lesson 21: the response of a claim is lost. The run stays
// dispatched, is redelivered after redelivery_after_s with a new dispatch
// token, and the old assignment is refused with 409 stale_dispatch, which
// the client classifies and discards silently.
func TestLostClaimRedeliveryAndStaleFencingLesson21(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	ob := h.outbox()
	runID := h.enqueue(agentID, "s1")

	// The first claim is processed but its response never arrives. We keep
	// the assignment the server created to play the old daemon later.
	h.loseResponses("POST", arp.PathClaim(daemonID), 1)
	_, err := c.Claim(ctx, arp.ClaimRequest{MaxRuns: 1})
	if client.KindOf(err) != client.KindTransient {
		t.Fatalf("lost response: kind %v (%v), want transient", client.KindOf(err), err)
	}
	oldToken := h.state(runID).DispatchToken
	if h.state(runID).Status != arp.StatusDispatched || oldToken == "" {
		t.Fatalf("run must be dispatched: %+v", h.state(runID))
	}
	// Claiming again at once gives nothing: the run is still dispatched.
	h.claim(c, 1, 0)

	h.clk.Advance(91 * time.Second)
	if _, err := c.Heartbeat(ctx, arp.HeartbeatRequest{Runtimes: []arp.HeartbeatRuntime{{ID: rtID, Status: arp.RuntimeAvailable}}}); err != nil {
		t.Fatal(err)
	}
	h.fb.Sweep()
	if st := h.state(runID).Status; st != arp.StatusQueued {
		t.Fatalf("after redelivery_after_s: %s, want queued", st)
	}
	a := h.claim(c, 1, 1)[0]
	if a.Run.ID != runID || a.Run.DispatchToken == oldToken {
		t.Fatal("redelivery must reuse the run with a new dispatch token")
	}

	// The old assignment: start, events, usage and complete are all stale.
	err = c.Start(ctx, runID, arp.StartRequest{DispatchToken: oldToken, RuntimeID: rtID})
	if !client.IsStaleDispatch(err) {
		t.Fatalf("stale start: %v", err)
	}
	stopped := make(chan error, 1)
	b := c.NewEventBatcher(client.EventBatcherOptions{RunID: runID, DispatchToken: oldToken, FlushInterval: 5 * time.Millisecond,
		OnStop: func(err error) { stopped <- err }})
	b.Add(arp.Event{Type: arp.EventText, Content: "ghost"})
	if err := <-stopped; !client.IsStaleDispatch(err) {
		t.Fatalf("batcher stop: %v", err)
	}
	_ = b.Close(ctx)
	if err := c.PutUsage(ctx, runID, arp.UsageRequest{DispatchToken: oldToken, Usage: []arp.Usage{{Provider: "claude", Model: "m", Input: 1}}}); !client.IsStaleDispatch(err) {
		t.Fatalf("stale usage: %v", err)
	}
	d, err := c.Deliver(ctx, ob, client.CompleteReport(runID, arp.CompleteRequest{DispatchToken: oldToken, Output: "ghost"}))
	if err != nil || d.Outcome != client.OutcomeStale {
		t.Fatalf("stale complete: %+v %v", d, err)
	}
	if p, _ := ob.Pending(); len(p) != 0 {
		t.Fatalf("stale report kept: %v", p)
	}
	if n := h.logs.Noisy(); len(n) != 0 {
		t.Fatalf("stale work must be discarded silently, got %v", n)
	}
	if st := h.state(runID); st.Status != arp.StatusDispatched || len(h.fb.Events(runID)) != 0 || len(h.fb.Usage(runID)) != 0 {
		t.Fatalf("stale calls had effects: %+v", st)
	}

	// The new assignment works.
	if err := c.Start(ctx, runID, arp.StartRequest{DispatchToken: a.Run.DispatchToken, RuntimeID: rtID}); err != nil {
		t.Fatal(err)
	}
	if d, err := c.CompleteRun(ctx, ob, runID, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken, Output: "ok"}); err != nil || d.Outcome != client.OutcomeDelivered {
		t.Fatalf("complete: %+v %v", d, err)
	}
}

// §14 idempotency: repeated complete, duplicate events (a batch resent after
// its response was lost), usage resent.
func TestIdempotency(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	ob := h.outbox()
	a := h.running(c, agentID, rtID, "s1")
	runID, tok := a.Run.ID, a.Run.DispatchToken

	// The first batch is stored but its response is lost: the batcher
	// resends the same seqs and the server ignores them.
	h.loseResponses("POST", arp.PathEvents(runID), 1)
	b := c.NewEventBatcher(client.EventBatcherOptions{RunID: runID, DispatchToken: tok, FlushInterval: 5 * time.Millisecond})
	b.Add(arp.Event{Type: arp.EventStatus, Code: "session_started"})
	b.Add(arp.Event{Type: arp.EventTurnEnd})
	if err := b.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := h.count("POST", arp.PathEvents(runID)); n < 2 {
		t.Fatalf("expected a resend, got %d event posts", n)
	}
	evs := h.fb.Events(runID)
	if len(evs) != 2 || evs[0].Seq != 1 || evs[1].Seq != 2 {
		t.Fatalf("events after resend: %+v", evs)
	}
	r, err := c.AppendEvents(ctx, runID, arp.EventsRequest{DispatchToken: tok, Events: []arp.Event{
		{Seq: 1, Type: arp.EventText, Content: "changed"}, {Seq: 3, Type: arp.EventText, Content: "new"},
	}})
	if err != nil || r != (arp.EventsResponse{Accepted: 1, Duplicates: 1}) {
		t.Fatalf("duplicates: %+v %v", r, err)
	}

	// Usage resent: overwrite, never a double count (lesson 10: usage is
	// cumulative).
	u := arp.UsageRequest{DispatchToken: tok, Usage: []arp.Usage{{Provider: "claude", Model: "m", Input: 10, Output: 5}}}
	for range 3 {
		if err := c.PutUsage(ctx, runID, u); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.fb.Usage(runID); len(got) != 1 || got[0].Input != 10 || got[0].Output != 5 {
		t.Fatalf("usage: %+v", got)
	}

	// Repeated complete: 200 with the current state, no effect.
	d, err := c.Deliver(ctx, ob, client.CompleteReport(runID, arp.CompleteRequest{DispatchToken: tok, Output: "first"}))
	if err != nil || d.Outcome != client.OutcomeDelivered || d.State.AlreadyTerminal {
		t.Fatalf("complete: %+v %v", d, err)
	}
	d, err = c.Deliver(ctx, ob, client.CompleteReport(runID, arp.CompleteRequest{DispatchToken: tok, Output: "second"}))
	if err != nil || d.Outcome != client.OutcomeDelivered || !d.State.AlreadyTerminal || d.State.Status != arp.StatusCompleted {
		t.Fatalf("repeated complete: %+v %v", d, err)
	}
	// A fail after complete is a no-op too: 200 already_terminal with
	// another status, i.e. a superseded report (README §6.4), dropped.
	d, err = c.Deliver(ctx, ob, client.FailReport(runID, arp.FailRequest{DispatchToken: tok, FailureReason: arp.FailAgentError, Message: "late"}))
	if err != nil || d.Outcome != client.OutcomeSuperseded || !d.State.AlreadyTerminal || d.State.Status != arp.StatusCompleted {
		t.Fatalf("fail after complete: %+v %v", d, err)
	}
	if st := h.state(runID); st.Status != arp.StatusCompleted || st.Output != "first" || len(h.fb.Runs()) != 1 {
		t.Fatalf("state changed: %+v", st)
	}
	if p, _ := ob.Pending(); len(p) != 0 {
		t.Fatalf("outbox: %v", p)
	}
}

// §14 recover-orphans: only once per process, after the outbox replay, and
// never touching pending_terminal_run_ids. The restart is a fresh Client on
// the same outbox directory. Lessons 22 and 24.
func TestRecoverOrphansAfterReplayLessons22And24(t *testing.T) {
	ctx := ctxT(t)
	h, c1, rtID, agentID := setup(t)
	dir := t.TempDir()
	ob1, err := client.OpenOutbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c1.Recover(ctx, ob1); err != nil {
		t.Fatal(err)
	}
	// A: finished, complete stuck in the outbox (server unreachable).
	// B: finished, complete stuck too; delivered by the replay at restart.
	// C: still running when the daemon crashes (an orphan), session pinned.
	runA := h.running(c1, agentID, rtID, "a")
	runB := h.running(c1, agentID, rtID, "b")
	runC := h.running(c1, agentID, rtID, "c")
	if err := c1.PutSession(ctx, runC.Run.ID, arp.SessionRequest{DispatchToken: runC.Run.DispatchToken, SessionID: "sess-c"}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []arp.RunAssignment{runA, runB} {
		h.fb.FailNext("POST", arp.PathComplete(a.Run.ID), 503, "", outboxAttempts)
		d, err := c1.CompleteRun(ctx, ob1, a.Run.ID, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken, Output: "done " + a.Run.ID, Branch: strp("agent/claude/" + a.Run.Subject.ID)})
		if err != nil || d.Outcome != client.OutcomePending {
			t.Fatalf("complete under 503: %+v %v", d, err)
		}
		// Lesson 22: an undelivered success is never a failure.
		if st := h.state(a.Run.ID).Status; st != arp.StatusRunning {
			t.Fatalf("run %s: %s, want still running", a.Run.Subject.ID, st)
		}
	}

	// Crash. A new process: same outbox directory, fresh Client.
	ob2, err := client.OpenOutbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	c2 := h.client()
	h.register(c2)
	h.fb.FailNext("POST", arp.PathComplete(runA.Run.ID), 503, "", 1) // A still cannot be delivered
	mark := len(h.calls())
	res, err := c2.Recover(ctx, ob2)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if strings.Join(res.Replay.Delivered, ",") != runB.Run.ID || strings.Join(res.PendingTerminalRunIDs, ",") != runA.Run.ID ||
		strings.Join(res.RecoveredRunIDs, ",") != runC.Run.ID {
		t.Fatalf("recover result: %+v (A=%s B=%s C=%s)", res, runA.Run.ID, runB.Run.ID, runC.Run.ID)
	}
	// Order on the wire: the replay comes before recover-orphans, which
	// carries exactly the still pending ids.
	calls := h.calls()[mark:]
	var recoverAt, lastComplete int
	for i, cl := range calls {
		if strings.HasSuffix(cl, "/complete") {
			lastComplete = i
		}
		if cl == "POST "+arp.PathRecoverOrphans(daemonID) {
			recoverAt = i
		}
	}
	if recoverAt == 0 || lastComplete > recoverAt {
		t.Fatalf("replay must precede recover-orphans: %v", calls)
	}
	var body arp.RecoverOrphansRequest
	for _, r := range h.requests() {
		if r.Path == arp.PathRecoverOrphans(daemonID) {
			_ = json.Unmarshal(r.Body, &body)
		}
	}
	if strings.Join(body.PendingTerminalRunIDs, ",") != runA.Run.ID {
		t.Fatalf("pending_terminal_run_ids on the wire: %v", body.PendingTerminalRunIDs)
	}

	if st := h.state(runB.Run.ID); st.Status != arp.StatusCompleted || st.Output != "done "+runB.Run.ID {
		t.Fatalf("B: %+v", st)
	}
	if st := h.state(runA.Run.ID); st.Status != arp.StatusRunning {
		t.Fatalf("A must be untouched by recover-orphans: %s", st.Status)
	}
	if st := h.state(runC.Run.ID); st.Status != arp.StatusFailed || st.FailureReason != arp.FailRuntimeRecovery {
		t.Fatalf("C: %+v", st)
	}

	// Lesson 24: no second recover-orphans in this process, not even after
	// a live re-registration.
	h.register(c2)
	if _, err := c2.Recover(ctx, ob2); !errors.Is(err, client.ErrAlreadyRecovered) {
		t.Fatalf("second recover: %v", err)
	}
	if n := h.count("POST", arp.PathRecoverOrphans(daemonID)); n != 2 { // one per process
		t.Fatalf("recover-orphans calls: %d", n)
	}

	// A later replay delivers A as a success.
	rep, err := c2.ReplayOutbox(ctx, ob2)
	if err != nil || strings.Join(rep.Delivered, ",") != runA.Run.ID {
		t.Fatalf("replay: %+v %v", rep, err)
	}
	if st := h.state(runA.Run.ID); st.Status != arp.StatusCompleted || st.Branch != "agent/claude/a" {
		t.Fatalf("A: %+v", st)
	}

	// C is retried (runtime_recovery is retryable) and inherits its session.
	retry := h.claim(c2, 4, 1)[0]
	if retry.Run.Subject.ID != "c" || retry.Run.Attempt != 2 || retry.Resume == nil ||
		retry.Resume.SessionID == nil || *retry.Resume.SessionID != "sess-c" || !retry.Resume.Expected || !retry.Workspace.Branch.Continue {
		t.Fatalf("retry of C: %+v", retry)
	}
}

// §14: a retry inherits session and branch when the session is not
// poisoned; a poisoned one starts over with a note in the prompt. Lessons 9
// and 14.
func TestRetryInheritsSessionAndBranch(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	ob := h.outbox()

	a := h.running(c, agentID, rtID, "s1")
	if err := c.PutSession(ctx, a.Run.ID, arp.SessionRequest{DispatchToken: a.Run.DispatchToken, SessionID: "sess-1"}); err != nil {
		t.Fatal(err)
	}
	d, err := c.Deliver(ctx, ob, client.FailReport(a.Run.ID, arp.FailRequest{
		DispatchToken: a.Run.DispatchToken, FailureReason: arp.FailProviderNetwork, Message: "network down",
		Branch: strp("agent/claude/s1-work"),
	}))
	if err != nil || d.Outcome != client.OutcomeDelivered || d.State.Status != arp.StatusFailed {
		t.Fatalf("fail: %+v %v", d, err)
	}
	r := h.claim(c, 1, 1)[0]
	if r.Run.ID == a.Run.ID || r.Run.Attempt != 2 || r.Resume == nil || r.Resume.SessionID == nil ||
		*r.Resume.SessionID != "sess-1" || !r.Resume.Expected ||
		r.Workspace.Branch.Name != "agent/claude/s1-work" || !r.Workspace.Branch.Continue {
		t.Fatalf("retry: run %+v resume %+v branch %+v", r.Run, r.Resume, r.Workspace.Branch)
	}
	if st := h.state(r.Run.ID); st.ParentRunID != a.Run.ID {
		t.Fatalf("parent_run_id: %q", st.ParentRunID)
	}

	// Poisoned session: no resume, continuity note in the prompt.
	p := h.running(c, agentID, rtID, "s2")
	if err := c.PutSession(ctx, p.Run.ID, arp.SessionRequest{DispatchToken: p.Run.DispatchToken, SessionID: "sess-2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Deliver(ctx, ob, client.FailReport(p.Run.ID, arp.FailRequest{
		DispatchToken: p.Run.DispatchToken, FailureReason: arp.FailProviderNetwork, Message: "x", SessionPoisoned: true,
	})); err != nil {
		t.Fatal(err)
	}
	r2 := h.claim(c, 1, 1)[0]
	if r2.Run.Subject.ID != "s2" || (r2.Resume != nil && (r2.Resume.SessionID != nil || r2.Resume.Expected)) ||
		!strings.HasPrefix(r2.Prompt, fakeboard.ContinuityNote) {
		t.Fatalf("poisoned retry: resume %+v prompt %q", r2.Resume, r2.Prompt)
	}

	// A non-retryable reason creates no retry.
	n := len(h.fb.Runs())
	x := h.running(c, agentID, rtID, "s3")
	if _, err := c.Deliver(ctx, ob, client.FailReport(x.Run.ID, arp.FailRequest{
		DispatchToken: x.Run.DispatchToken, FailureReason: arp.FailContextOverflow, Message: "too long",
	})); err != nil {
		t.Fatal(err)
	}
	if got := len(h.fb.Runs()); got != n+1 {
		t.Fatalf("context_overflow must not be retried: %d runs, want %d", got, n+1)
	}
}

// §14: the run token is rejected once the run is terminal (README §7); it
// is never accepted on device endpoints.
func TestRunTokenRejectedAfterTerminal(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	a := h.running(c, agentID, rtID, "s1")

	self := func() int {
		req, err := http.NewRequestWithContext(ctx, "GET", h.hs.URL+arp.PathSelf(a.Run.ID), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+a.RunToken.Value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if st := self(); st != 200 {
		t.Fatalf("self while running: %d", st)
	}
	// A run token is not a device token.
	rc := h.client(func(o *client.Options) { o.Token = a.RunToken.Value })
	if _, err := rc.Status(ctx, a.Run.ID); !client.IsUnauthorized(err) {
		t.Fatalf("run token on a device endpoint: %v", err)
	}

	if _, err := c.CompleteRun(ctx, h.outbox(), a.Run.ID, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken}); err != nil {
		t.Fatal(err)
	}
	if st := self(); st != 401 {
		t.Fatalf("self after terminal: %d, want 401", st)
	}
	if st := h.state(a.Run.ID); st.Output != "" {
		t.Fatalf("empty output must stay empty: %q", st.Output)
	}
}

// §14: max_runs 0 is valid and assigns nothing.
func TestMaxRunsZero(t *testing.T) {
	ctx := ctxT(t)
	h, c, _, agentID := setup(t)
	runID := h.enqueue(agentID, "s1")
	h.claim(c, 0, 0)
	var body map[string]any
	for _, r := range h.requests() {
		if r.Path == arp.PathClaim(daemonID) {
			_ = json.Unmarshal(r.Body, &body)
		}
	}
	if v, ok := body["max_runs"]; !ok || v != float64(0) {
		t.Fatalf("max_runs must be sent as 0: %v", body)
	}
	if st := h.state(runID).Status; st != arp.StatusQueued {
		t.Fatalf("status %s", st)
	}
	// Out of range values never leave the client.
	before := len(h.calls())
	if _, err := c.Claim(ctx, arp.ClaimRequest{MaxRuns: arp.MaxClaimRuns + 1}); err == nil {
		t.Fatal("max_runs 33 accepted")
	}
	if len(h.calls()) != before {
		t.Fatal("an invalid claim reached the server")
	}
}

// §14: NUL bytes are removed from every string the server receives.
func TestNULBytesStripped(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	ob := h.outbox()
	a := h.running(c, agentID, rtID, "s1")
	b := c.NewEventBatcher(client.EventBatcherOptions{RunID: a.Run.ID, DispatchToken: a.Run.DispatchToken, FlushInterval: 5 * time.Millisecond})
	b.Add(arp.Event{Type: arp.EventToolStart, CallID: "c\x001", Tool: "Ba\x00sh", Input: json.RawMessage(`{"k\u0000":"v\u0000w"}`)})
	b.Add(arp.Event{Type: arp.EventToolEnd, CallID: "c\x001", Status: "ok", Output: "o\x00ut"})
	if err := b.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.PutSession(ctx, a.Run.ID, arp.SessionRequest{DispatchToken: a.Run.DispatchToken, SessionID: "se\x00ss"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CompleteRun(ctx, ob, a.Run.ID, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken, Output: "fi\x00nal", Branch: strp("b\x00r")}); err != nil {
		t.Fatal(err)
	}
	evs := h.fb.Events(a.Run.ID)
	if len(evs) != 2 || evs[0].CallID != "c1" || evs[0].Tool != "Bash" || string(evs[0].Input) != `{"k":"vw"}` || evs[1].Output != "out" {
		t.Fatalf("events: %s", mustJSON(t, evs))
	}
	if st := h.state(a.Run.ID); st.Output != "final" || st.SessionID != "sess" || st.Branch != "br" {
		t.Fatalf("state: %+v", st)
	}
}

// README §8: events are accepted for late_event_grace_s after the terminal
// outcome (the daemon's final flush), then refused with 409
// invalid_transition, which stops the batcher and the snapshot sender.
func TestLateEventsGrace(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	a := h.running(c, agentID, rtID, "s1")
	if _, err := c.CompleteRun(ctx, h.outbox(), a.Run.ID, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken, Output: "ok"}); err != nil {
		t.Fatal(err)
	}
	b := c.NewEventBatcher(client.EventBatcherOptions{RunID: a.Run.ID, DispatchToken: a.Run.DispatchToken, FlushInterval: 5 * time.Millisecond})
	b.Add(arp.Event{Type: arp.EventTurnEnd})
	if err := b.Close(ctx); err != nil {
		t.Fatalf("late flush within grace: %v", err)
	}
	if err := c.PutUsage(ctx, a.Run.ID, arp.UsageRequest{DispatchToken: a.Run.DispatchToken, Usage: []arp.Usage{{Provider: "claude", Model: "m", Input: 3}}}); err != nil {
		t.Fatalf("late usage within grace: %v", err)
	}
	if len(h.fb.Events(a.Run.ID)) != 1 {
		t.Fatal("late event not stored")
	}

	h.clk.Advance(61 * time.Second)
	stopped := make(chan error, 2)
	b2 := c.NewEventBatcher(client.EventBatcherOptions{RunID: a.Run.ID, DispatchToken: a.Run.DispatchToken, FlushInterval: 5 * time.Millisecond,
		OnStop: func(err error) { stopped <- err }})
	b2.Add(arp.Event{Type: arp.EventTurnEnd})
	if err := <-stopped; client.KindOf(err) != client.KindInvalidTransition {
		t.Fatalf("after grace: %v", err)
	}
	_ = b2.Close(ctx)
	s := c.NewSnapshotSender(client.SnapshotSenderOptions{RunID: a.Run.ID, DispatchToken: a.Run.DispatchToken, Interval: 5 * time.Millisecond,
		OnStop: func(err error) { stopped <- err }})
	s.SetUsage(arp.Usage{Provider: "claude", Model: "m", Input: 4})
	if err := <-stopped; client.KindOf(err) != client.KindInvalidTransition {
		t.Fatalf("usage after grace: %v", err)
	}
	_ = s.Close(ctx)
	if u := h.fb.Usage(a.Run.ID); len(u) != 1 || u[0].Input != 3 {
		t.Fatalf("usage changed after grace: %+v", u)
	}
}

// README §8 limits: the batcher's 1 MiB budget must hold against the
// server's hard limit even when JSON escaping inflates the payload.
func TestEventBatchSizeAgainstServerLimit(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	a := h.running(c, agentID, rtID, "s1")
	b := c.NewEventBatcher(client.EventBatcherOptions{RunID: a.Run.ID, DispatchToken: a.Run.DispatchToken, FlushInterval: 5 * time.Millisecond})
	chunk := strings.Repeat("<a&b>\"\\\t", (60<<10)/9)
	const n = 12 // about 2 MiB once escaped: several batches
	for i := range n {
		b.Add(arp.Event{Type: arp.EventToolEnd, CallID: "c", Status: "ok", Output: chunk + string(rune('A'+i%26))})
	}
	if err := b.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(h.fb.Events(a.Run.ID)); got != n || b.Dropped() != 0 {
		t.Fatalf("stored %d of %d events, dropped %d", got, n, b.Dropped())
	}
	for _, r := range h.requests() {
		if r.Path == arp.PathEvents(a.Run.ID) && len(r.Body) > arp.MaxEventBatchBytes {
			t.Fatalf("batch of %d bytes", len(r.Body))
		}
	}
}

// README §3/§8: JSON is UTF-8 and content/output are at most 64 KiB.
// Invalid UTF-8 from a tool (binary output) must not make the batch exceed
// the limit once encoded, or the server refuses the whole batch and the
// other events in it are lost.
func TestEventsWithInvalidUTF8(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	a := h.running(c, agentID, rtID, "s1")
	b := c.NewEventBatcher(client.EventBatcherOptions{RunID: a.Run.ID, DispatchToken: a.Run.DispatchToken, FlushInterval: 5 * time.Millisecond})
	b.Add(arp.Event{Type: arp.EventStatus, Code: "session_started"})
	b.Add(arp.Event{Type: arp.EventToolEnd, CallID: "c1", Status: "ok", Output: strings.Repeat("\xff", 60<<10)})
	b.Add(arp.Event{Type: arp.EventText, Content: "ok\xfe" + strings.Repeat("y", 40<<10)})
	b.Add(arp.Event{Type: arp.EventTurnEnd})
	if err := b.Close(ctx); err != nil {
		t.Fatal(err)
	}
	evs := h.fb.Events(a.Run.ID)
	if len(evs) != 4 || b.Dropped() != 0 {
		t.Fatalf("stored %d of 4 events, dropped %d", len(evs), b.Dropped())
	}
	for _, e := range evs {
		if len(e.Output) > arp.MaxEventFieldBytes || len(e.Content) > arp.MaxEventFieldBytes ||
			!utf8.ValidString(e.Output) || !utf8.ValidString(e.Content) {
			t.Fatalf("event %d: output %d bytes, content %d bytes", e.Seq, len(e.Output), len(e.Content))
		}
	}
	if evs[1].Output == "" || evs[2].Content == "" {
		t.Fatalf("sanitized fields must not be emptied: %q %q", evs[1].Output, evs[2].Content[:8])
	}
}
