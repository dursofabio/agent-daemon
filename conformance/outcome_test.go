package conformance_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/client"
	"github.com/dursofabio/agent-daemon/fakeboard"
)

// README §6.4: the status poll sees cancel_requested; the daemon stops the
// agent and acknowledges, reporting the branch.
func TestCancelRequestedDuringRun(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	ob := h.outbox()
	a := h.running(c, agentID, rtID, "s1")

	st, err := c.Status(ctx, a.Run.ID)
	if err != nil || st.CancelRequested || st.Status != arp.StatusRunning {
		t.Fatalf("status before cancel: %+v %v", st, err)
	}
	h.fb.RequestCancel(a.Run.ID)
	st, err = c.Status(ctx, a.Run.ID)
	if err != nil || !st.CancelRequested || st.Status != arp.StatusRunning {
		t.Fatalf("cancel_requested is a flag, the run stays running: %+v %v", st, err)
	}
	d, err := c.Deliver(ctx, ob, client.CancelAckReport(a.Run.ID, arp.CancelAckRequest{
		DispatchToken: a.Run.DispatchToken, SessionID: strp("sess-1"), Branch: strp("agent/claude/s1"), CleanupConfirmed: true,
	}))
	if err != nil || d.Outcome != client.OutcomeDelivered || d.State.Status != arp.StatusCancelled {
		t.Fatalf("cancel-ack: %+v %v", d, err)
	}
	s := h.state(a.Run.ID)
	if s.Status != arp.StatusCancelled || !s.CleanupConfirmed || s.Branch != "agent/claude/s1" || s.SessionID != "sess-1" {
		t.Fatalf("state: %+v", s)
	}
	// Repeated: already terminal, 200.
	d, err = c.Deliver(ctx, ob, client.CancelAckReport(a.Run.ID, arp.CancelAckRequest{DispatchToken: a.Run.DispatchToken}))
	if err != nil || d.Outcome != client.OutcomeDelivered || !d.State.AlreadyTerminal {
		t.Fatalf("repeated cancel-ack: %+v %v", d, err)
	}
}

// Lesson 23: a cancellation arriving between the agent's exit and complete
// wins. CompleteRun sends nothing and returns ErrCancelRequested; the daemon
// acknowledges the cancellation instead.
func TestCancelBetweenExitAndCompleteLesson23(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	ob := h.outbox()
	a := h.running(c, agentID, rtID, "s1")

	// The agent has exited with a result; the user cancels just now.
	h.fb.RequestCancel(a.Run.ID)
	_, err := c.CompleteRun(ctx, ob, a.Run.ID, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken, Output: "result"})
	if !errors.Is(err, client.ErrCancelRequested) {
		t.Fatalf("CompleteRun: %v, want ErrCancelRequested", err)
	}
	if n := h.count("POST", arp.PathComplete(a.Run.ID)); n != 0 {
		t.Fatalf("complete was sent %d times", n)
	}
	if p, _ := ob.Pending(); len(p) != 0 {
		t.Fatalf("nothing must be stored: %v", p)
	}
	d, err := c.Deliver(ctx, ob, client.CancelAckReport(a.Run.ID, arp.CancelAckRequest{DispatchToken: a.Run.DispatchToken, CleanupConfirmed: true}))
	if err != nil || d.State.Status != arp.StatusCancelled {
		t.Fatalf("cancel-ack: %+v %v", d, err)
	}
	if s := h.state(a.Run.ID); s.Status != arp.StatusCancelled || s.Output != "" {
		t.Fatalf("state: %+v", s)
	}
}

// README §11 cancel_ack_timeout_s: without an ack the sweeper cancels the
// run; the late complete is refused by the final check and the late ack is
// a 200 already_terminal.
func TestCancelAckTimeout(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	ob := h.outbox()
	a := h.running(c, agentID, rtID, "s1")
	h.fb.RequestCancel(a.Run.ID)
	h.clk.Advance(121 * time.Second)
	if _, err := c.Heartbeat(ctx, arp.HeartbeatRequest{Runtimes: []arp.HeartbeatRuntime{{ID: rtID, Status: arp.RuntimeAvailable}}}); err != nil {
		t.Fatal(err)
	}
	h.fb.Sweep()
	if s := h.state(a.Run.ID); s.Status != arp.StatusCancelled {
		t.Fatalf("after cancel_ack_timeout_s: %s", s.Status)
	}
	if _, err := c.CompleteRun(ctx, ob, a.Run.ID, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken}); !errors.Is(err, client.ErrCancelRequested) {
		t.Fatalf("CompleteRun on a cancelled run: %v", err)
	}
	d, err := c.Deliver(ctx, ob, client.CancelAckReport(a.Run.ID, arp.CancelAckRequest{DispatchToken: a.Run.DispatchToken}))
	if err != nil || d.Outcome != client.OutcomeDelivered || !d.State.AlreadyTerminal || d.State.Status != arp.StatusCancelled {
		t.Fatalf("late cancel-ack: %+v %v", d, err)
	}
}

// README §5: a dispatched run is cancelled at once; the daemon's start is
// then an invalid transition (not stale: the assignment is still current),
// which the client does not retry.
func TestCancelWhileDispatched(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	runID := h.enqueue(agentID, "s1")
	a := h.claim(c, 1, 1)[0]
	h.fb.RequestCancel(runID)
	err := c.Start(ctx, runID, arp.StartRequest{DispatchToken: a.Run.DispatchToken, RuntimeID: rtID})
	if client.KindOf(err) != client.KindInvalidTransition || client.IsRetryable(err) {
		t.Fatalf("start after cancel: kind %v (%v)", client.KindOf(err), err)
	}
	st, err := c.Status(ctx, runID)
	if err != nil || st.Status != arp.StatusCancelled {
		t.Fatalf("status: %+v %v", st, err)
	}
}

// README §11 and lesson 22: complete under transient faults (5xx, 408, 429)
// stays on disk and the run stays running; a later replay delivers it. 429
// honours Retry-After.
func TestOutboxTransientFaultsLesson22(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   arp.ErrorCode
	}{
		{"503", 503, ""},
		{"500", 500, ""},
		{"408", 408, ""},
		{"429", 429, arp.CodeRateLimited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := ctxT(t)
			h := newHarness(t)
			waits := &immediate{}
			c := h.client(func(o *client.Options) {
				o.After = waits.After
				// Backoff far below Retry-After, so that honouring it shows.
				o.OutboxRetry = client.Backoff{Initial: time.Millisecond, Attempts: outboxAttempts}
			})
			rtID, _ := h.register(c)
			agentID := h.agent(1)
			ob := h.outbox()
			a := h.running(c, agentID, rtID, "s1")

			h.fb.FailNext("POST", arp.PathComplete(a.Run.ID), tc.status, tc.code, outboxAttempts)
			d, err := c.CompleteRun(ctx, ob, a.Run.ID, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken, Output: "done", Branch: strp("b1")})
			if err != nil || d.Outcome != client.OutcomePending || !client.IsRetryable(d.Err) {
				t.Fatalf("deliver: %+v %v", d, err)
			}
			if n := h.count("POST", arp.PathComplete(a.Run.ID)); n != outboxAttempts {
				t.Fatalf("attempts: %d, want %d", n, outboxAttempts)
			}
			if p, _ := ob.Pending(); strings.Join(p, ",") != a.Run.ID {
				t.Fatalf("report must stay on disk: %v", p)
			}
			if s := h.state(a.Run.ID); s.Status != arp.StatusRunning {
				t.Fatalf("an undelivered success must never become a failure: %s", s.Status)
			}
			for _, w := range waits.Delays() {
				if tc.status == 429 && w < time.Second {
					t.Fatalf("Retry-After: 1 not honoured: waits %v", waits.Delays())
				}
				if tc.status != 429 && w >= time.Second {
					t.Fatalf("unexpected wait without Retry-After: %v", waits.Delays())
				}
			}
			if len(waits.Delays()) != outboxAttempts-1 {
				t.Fatalf("waits: %v", waits.Delays())
			}
			res, err := c.ReplayOutbox(ctx, ob)
			if err != nil || strings.Join(res.Delivered, ",") != a.Run.ID {
				t.Fatalf("replay: %+v %v", res, err)
			}
			if s := h.state(a.Run.ID); s.Status != arp.StatusCompleted || s.Output != "done" || s.Branch != "b1" {
				t.Fatalf("state: %+v", s)
			}
			if p, _ := ob.Pending(); len(p) != 0 {
				t.Fatalf("outbox: %v", p)
			}
		})
	}
}

// README §11 quarantine: only after 3 permanent rejections spread over at
// least 10 minutes. A quarantined complete becomes a synthetic
// fail(agent_error) with the original session and branch, which the server
// accepts; the original is kept for diagnosis.
func TestOutboxQuarantineSyntheticFail(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	ob := h.outbox()
	a := h.running(c, agentID, rtID, "s1")
	h.fb.FailNext("POST", arp.PathComplete(a.Run.ID), 400, arp.CodeInvalidRequest, 10)

	d, err := c.CompleteRun(ctx, ob, a.Run.ID, arp.CompleteRequest{
		DispatchToken: a.Run.DispatchToken, Output: "done", SessionID: strp("sess-q"), Branch: strp("agent/claude/q"),
	})
	if err != nil || d.Outcome != client.OutcomePending {
		t.Fatalf("first rejection: %+v %v", d, err)
	}
	if n := h.count("POST", arp.PathComplete(a.Run.ID)); n != 1 {
		t.Fatalf("a permanent rejection is not retried by Deliver: %d attempts", n)
	}
	// Three rejections within two minutes: not yet.
	for range 2 {
		h.clk.Advance(time.Minute)
		res, err := c.ReplayOutbox(ctx, ob)
		if err != nil || strings.Join(res.Pending, ",") != a.Run.ID || len(res.Quarantined) != 0 {
			t.Fatalf("replay: %+v %v", res, err)
		}
	}
	if s := h.state(a.Run.ID); s.Status != arp.StatusRunning {
		t.Fatalf("before quarantine: %s", s.Status)
	}
	// Ten minutes after the first rejection: quarantine + synthetic fail.
	h.clk.Advance(8 * time.Minute)
	res, err := c.ReplayOutbox(ctx, ob)
	if err != nil || strings.Join(res.Quarantined, ",") != a.Run.ID || len(res.Pending) != 0 {
		t.Fatalf("quarantine: %+v %v", res, err)
	}
	s := h.state(a.Run.ID)
	if s.Status != arp.StatusFailed || s.FailureReason != arp.FailAgentError || s.SessionPoisoned ||
		s.SessionID != "sess-q" || s.Branch != "agent/claude/q" || !strings.Contains(s.Message, "400") {
		t.Fatalf("synthetic fail: %+v", s)
	}
	if n := len(h.fb.Runs()); n != 1 {
		t.Fatalf("agent_error must not be retried: %d runs", n)
	}
	if p, _ := ob.Pending(); len(p) != 0 {
		t.Fatalf("outbox: %v", p)
	}
	q, err := ob.GetQuarantined(a.Run.ID, client.ReportComplete)
	if err != nil || q.Complete == nil || q.Complete.Output != "done" || len(q.Rejections) != 4 {
		t.Fatalf("quarantined original: %+v %v", q, err)
	}
	if n := h.count("POST", arp.PathFail(a.Run.ID)); n != 1 {
		t.Fatalf("synthetic fail sent %d times", n)
	}
}

// Idempotency end to end: the responses of start and complete are lost.
// Repeating start on a running run is a 200; repeating complete is a 200
// already_terminal, so the outbox counts it as delivered and removes it.
func TestLostStartAndCompleteResponses(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, agentID := setup(t)
	ob := h.outbox()
	runID := h.enqueue(agentID, "s1")
	a := h.claim(c, 1, 1)[0]

	h.loseResponses("POST", arp.PathStart(runID), 1)
	start := arp.StartRequest{DispatchToken: a.Run.DispatchToken, RuntimeID: rtID}
	if err := c.Start(ctx, runID, start); !client.IsRetryable(err) {
		t.Fatalf("lost start response: %v", err)
	}
	if err := c.Start(ctx, runID, start); err != nil {
		t.Fatalf("repeated start: %v", err)
	}

	h.loseResponses("POST", arp.PathComplete(runID), 1)
	d, err := c.CompleteRun(ctx, ob, runID, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken, Output: "done"})
	if err != nil || d.Outcome != client.OutcomeDelivered || !d.State.AlreadyTerminal || d.State.Status != arp.StatusCompleted {
		t.Fatalf("complete after a lost response: %+v %v", d, err)
	}
	if p, _ := ob.Pending(); len(p) != 0 {
		t.Fatalf("outbox: %v", p)
	}
	if s := h.state(runID); s.Output != "done" {
		t.Fatalf("state: %+v", s)
	}
}

// README §10: capabilities are read again at start and the server fails
// closed. An agent with a policy needs policy.enforce; without it start is
// 422 capability_required and the agent must not be launched.
func TestStartCapabilityRequired(t *testing.T) {
	ctx := ctxT(t)
	h, c, rtID, _ := setup(t)
	agentID := h.fb.CreateAgent(fakeboard.AgentSpec{DaemonID: daemonID, Provider: "claude", Policy: &arp.Policy{Profile: "default"}})
	runID := h.enqueue(agentID, "s1")
	a := h.claim(c, 1, 1)[0]
	err := c.Start(ctx, runID, arp.StartRequest{DispatchToken: a.Run.DispatchToken, RuntimeID: rtID})
	if client.KindOf(err) != client.KindCapabilityRequired {
		t.Fatalf("start without policy.enforce: %v", err)
	}
	enforcing := h.client(func(o *client.Options) {
		o.Capabilities = append(o.Capabilities, arp.CapPolicyEnforce)
	})
	if err := enforcing.Start(ctx, runID, arp.StartRequest{DispatchToken: a.Run.DispatchToken, RuntimeID: rtID}); err != nil {
		t.Fatalf("start with policy.enforce: %v", err)
	}
}

// Documents current behaviour (README ambiguity, §11 vs §4.3): 401 and 403
// on a terminal report are credential problems, not rejections of the
// report. They are never counted towards quarantine, so the report stays in
// the outbox indefinitely and no synthetic fail is sent, and the run stays
// running. §11 counts every 4xx except 408/429 as a permanent rejection;
// §4.3 says runs in progress keep their outbox after a 401.
func TestOutboxCredentialErrorsNeverQuarantine(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   arp.ErrorCode
	}{{401, arp.CodeTokenInvalid}, {403, arp.CodeForbidden}} {
		t.Run(string(tc.code), func(t *testing.T) {
			ctx := ctxT(t)
			h, c, rtID, agentID := setup(t)
			ob := h.outbox()
			a := h.running(c, agentID, rtID, "s1")
			h.fb.FailNext("POST", arp.PathComplete(a.Run.ID), tc.status, tc.code, 100)
			if _, err := c.CompleteRun(ctx, ob, a.Run.ID, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken, Output: "done"}); err != nil {
				t.Fatal(err)
			}
			for range 4 {
				h.clk.Advance(5 * time.Minute)
				res, err := c.ReplayOutbox(ctx, ob)
				if err != nil || strings.Join(res.Pending, ",") != a.Run.ID || len(res.Quarantined) != 0 {
					t.Fatalf("replay: %+v %v", res, err)
				}
			}
			if n := h.count("POST", arp.PathFail(a.Run.ID)); n != 0 {
				t.Fatalf("synthetic fail sent %d times", n)
			}
			if s := h.state(a.Run.ID); s.Status != arp.StatusRunning {
				t.Fatalf("state: %s", s.Status)
			}
		})
	}
}
