package fakeboard_test

// One test per README §14 conformance item (server side). Wake items are in
// wake_test.go.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/fakeboard"
)

// §14: fencing, start with an old token → 409.
func TestConformanceStartWithOldTokenIsStale(t *testing.T) {
	e, agentID, rtID := setup(t)
	e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	old := e.claim(1)[0]

	e.clk.Advance(91 * time.Second)
	e.heartbeat([]string{rtID})
	e.srv.Sweep()
	fresh := e.claim(1)[0]
	if fresh.Run.ID != old.Run.ID || fresh.Run.DispatchToken == old.Run.DispatchToken {
		t.Fatalf("redelivery must reuse the run with a new dispatch token")
	}
	e.fails(409, arp.CodeStaleDispatch, "POST", arp.PathStart(old.Run.ID), e.token,
		arp.StartRequest{DispatchToken: old.Run.DispatchToken, RuntimeID: rtID})
	e.start(fresh, rtID)
}

// §14: idempotency, repeated complete → 200 without effects.
func TestConformanceCompleteIsIdempotent(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	var first, second arp.TerminalState
	e.must(200, "POST", arp.PathComplete(a.Run.ID), e.token,
		arp.CompleteRequest{DispatchToken: a.Run.DispatchToken, Output: "done"}, &first)
	e.must(200, "POST", arp.PathComplete(a.Run.ID), e.token,
		arp.CompleteRequest{DispatchToken: a.Run.DispatchToken, Output: "other"}, &second)
	if first.Status != arp.StatusCompleted || first.AlreadyTerminal {
		t.Fatalf("first: %+v", first)
	}
	if second.Status != arp.StatusCompleted || !second.AlreadyTerminal {
		t.Fatalf("second: %+v", second)
	}
	// A fail after complete is also a no-op.
	var third arp.TerminalState
	e.must(200, "POST", arp.PathFail(a.Run.ID), e.token,
		arp.FailRequest{DispatchToken: a.Run.DispatchToken, FailureReason: arp.FailAgentError}, &third)
	if st := e.state(a.Run.ID); st.Output != "done" || st.Status != arp.StatusCompleted || !third.AlreadyTerminal {
		t.Fatalf("state changed: %+v", st)
	}
	if len(e.srv.Runs()) != 1 {
		t.Fatal("no retry expected")
	}
}

// §14: idempotency, duplicate events are ignored; gaps are tolerated.
func TestConformanceDuplicateEventsIgnored(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	batch := arp.EventsRequest{DispatchToken: a.Run.DispatchToken, Events: []arp.Event{
		{Seq: 1, Type: arp.EventText, Content: "a"},
		{Seq: 2, Type: arp.EventText, Content: "b"},
	}}
	var r1, r2 arp.EventsResponse
	e.must(200, "POST", arp.PathEvents(a.Run.ID), e.token, batch, &r1)
	batch.Events = append(batch.Events, arp.Event{Seq: 5, Type: arp.EventTurnEnd}) // gap 3..4
	batch.Events[0].Content = "changed"
	e.must(200, "POST", arp.PathEvents(a.Run.ID), e.token, batch, &r2)
	if r1 != (arp.EventsResponse{Accepted: 2}) || r2 != (arp.EventsResponse{Accepted: 1, Duplicates: 2}) {
		t.Fatalf("responses: %+v %+v", r1, r2)
	}
	evs := e.srv.Events(a.Run.ID)
	if len(evs) != 3 || evs[0].Content != "a" || evs[2].Seq != 5 {
		t.Fatalf("events: %+v", evs)
	}
}

// §14: idempotency, usage sent again → no double counting. Lesson 10:
// usage is cumulative, so the server overwrites instead of adding.
func TestConformanceUsageOverwrites(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	put := func(in int64) {
		e.must(204, "PUT", arp.PathUsage(a.Run.ID), e.token, arp.UsageRequest{
			DispatchToken: a.Run.DispatchToken,
			Usage: []arp.Usage{
				{Provider: "claude", Model: "m1", Input: in, Output: 1},
				{Provider: "claude", Model: "m2", Input: 7},
			},
		}, nil)
	}
	put(10)
	put(10)
	put(25)
	u := e.srv.Usage(a.Run.ID)
	if len(u) != 2 || u[0].Input != 25 || u[1].Input != 7 {
		t.Fatalf("usage: %+v", u)
	}
}

// §14: redelivery after a lost claim response. Lesson 21.
func TestConformanceRedeliveryAfterLostClaim(t *testing.T) {
	e, agentID, rtID := setup(t)
	id := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	lost := e.claim(1)[0] // response "lost": no lease, no start

	e.clk.Advance(89 * time.Second)
	e.heartbeat([]string{rtID})
	e.srv.Sweep()
	if st := e.state(id); st.Status != arp.StatusDispatched {
		t.Fatalf("redelivered too early: %s", st.Status)
	}
	e.clk.Advance(2 * time.Second)
	e.srv.Sweep()
	st := e.state(id)
	if st.Status != arp.StatusQueued || st.DispatchToken != "" || st.RunToken != "" {
		t.Fatalf("after redelivery: %+v", st)
	}
	// The old run token died with the assignment.
	e.fails(401, arp.CodeTokenInvalid, "GET", arp.PathSelf(id), lost.RunToken.Value, nil)
	// Every fenced call with the old token is stale.
	e.fails(409, arp.CodeStaleDispatch, "POST", arp.PathPrepareLease(id), e.token,
		arp.FencedRequest{DispatchToken: lost.Run.DispatchToken})
	again := e.claim(1)
	if len(again) != 1 || again[0].Run.ID != id || again[0].Run.Attempt != 1 {
		t.Fatalf("reclaim: %+v", again)
	}
}

// §14: recover-orphans leaves pending_terminal_run_ids alone and fails the rest.
// Lesson 22: a success still in the outbox never becomes a failure.
func TestConformanceRecoverOrphansSkipsPending(t *testing.T) {
	e, _, rtID := setup(t)
	agentID := e.srv.CreateAgent(fakeboard.AgentSpec{DaemonID: e.daemonID, Provider: "claude", Concurrency: 3})
	for _, s := range []string{"a", "b", "c"} {
		e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject(s)})
	}
	runs := e.claim(4)
	if len(runs) != 3 {
		t.Fatalf("claimed %d", len(runs))
	}
	e.start(runs[0], rtID)
	e.start(runs[1], rtID)
	// runs[2] stays dispatched.

	pending := runs[0].Run.ID
	var resp arp.RecoverOrphansResponse
	e.must(200, "POST", arp.PathRecoverOrphans(e.daemonID), e.token,
		arp.RecoverOrphansRequest{PendingTerminalRunIDs: []string{pending}}, &resp)
	if len(resp.RecoveredRunIDs) != 2 {
		t.Fatalf("recovered: %v", resp.RecoveredRunIDs)
	}
	if st := e.state(pending); st.Status != arp.StatusRunning {
		t.Fatalf("pending run touched: %s", st.Status)
	}
	for _, id := range resp.RecoveredRunIDs {
		st := e.state(id)
		if st.Status != arp.StatusFailed || st.FailureReason != arp.FailRuntimeRecovery {
			t.Fatalf("orphan %s: %+v", id, st)
		}
	}
	// The outbox replay of the pending run still succeeds afterwards.
	e.must(200, "POST", arp.PathComplete(pending), e.token,
		arp.CompleteRequest{DispatchToken: runs[0].Run.DispatchToken, Output: "ok"}, nil)
	// runtime_recovery is retryable: two retries queued.
	retries := 0
	for _, st := range e.srv.Runs() {
		if st.ParentRunID != "" {
			retries++
			if st.Status != arp.StatusQueued || st.Attempt != 2 {
				t.Fatalf("retry: %+v", st)
			}
		}
	}
	if retries != 2 {
		t.Fatalf("retries: %d", retries)
	}
}

// §14: a retry inherits session and branch when the session is not poisoned.
// Lesson 14: never restart from scratch after tools have run.
func TestConformanceRetryInheritsSessionAndBranch(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	e.must(204, "PUT", arp.PathSession(a.Run.ID), e.token,
		arp.SessionRequest{DispatchToken: a.Run.DispatchToken, SessionID: "sess-1"}, nil)
	e.must(200, "POST", arp.PathFail(a.Run.ID), e.token, arp.FailRequest{
		DispatchToken: a.Run.DispatchToken, FailureReason: arp.FailProviderNetwork,
		Message: "network down", Branch: strp("agent/claude/s1-work"),
	}, nil)

	retry := e.claim(1)
	if len(retry) != 1 {
		t.Fatal("no retry claimed")
	}
	r := retry[0]
	if r.Run.ID == a.Run.ID || r.Run.Attempt != 2 {
		t.Fatalf("retry run: %+v", r.Run)
	}
	if r.Resume == nil || !r.Resume.Expected || r.Resume.SessionID == nil || *r.Resume.SessionID != "sess-1" {
		t.Fatalf("resume: %+v", r.Resume)
	}
	if !r.Workspace.Branch.Continue || r.Workspace.Branch.Name != "agent/claude/s1-work" {
		t.Fatalf("branch: %+v", r.Workspace.Branch)
	}
	if st := e.state(r.Run.ID); st.ParentRunID != a.Run.ID {
		t.Fatalf("parent: %q", st.ParentRunID)
	}
	if r.Prompt != "do it" {
		t.Fatalf("prompt changed: %q", r.Prompt)
	}

	// The second failure exhausts MaxAttempts (2): no third run.
	e.start(r, rtID)
	e.must(200, "POST", arp.PathFail(r.Run.ID), e.token, arp.FailRequest{
		DispatchToken: r.Run.DispatchToken, FailureReason: arp.FailProviderNetwork,
	}, nil)
	if n := len(e.srv.Runs()); n != 2 {
		t.Fatalf("runs: %d", n)
	}
}

// Lesson 9: a poisoned session is never resumed.
func TestRetryWithPoisonedSessionStartsFresh(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	e.must(200, "POST", arp.PathFail(a.Run.ID), e.token, arp.FailRequest{
		DispatchToken: a.Run.DispatchToken, FailureReason: arp.FailRuntimeRecovery,
		SessionID: strp("sess-1"), SessionPoisoned: true,
	}, nil)
	if !e.state(a.Run.ID).SessionPoisoned {
		t.Fatal("parent not marked poisoned")
	}
	r := e.claim(1)[0]
	if r.Resume == nil || r.Resume.Expected || r.Resume.SessionID != nil {
		t.Fatalf("resume: %+v", r.Resume)
	}
	if !strings.HasPrefix(r.Prompt, fakeboard.ContinuityNote) || !strings.HasSuffix(r.Prompt, "do it") {
		t.Fatalf("prompt: %q", r.Prompt)
	}
}

// Lesson 9: context overflow poisons the session.
func TestNonRetryableFailureHasNoRetry(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	e.must(200, "POST", arp.PathFail(a.Run.ID), e.token, arp.FailRequest{
		DispatchToken: a.Run.DispatchToken, FailureReason: arp.FailContextOverflow, SessionID: strp("x"),
	}, nil)
	st := e.state(a.Run.ID)
	if !st.SessionPoisoned || len(e.srv.Runs()) != 1 {
		t.Fatalf("context_overflow: poisoned=%v runs=%d", st.SessionPoisoned, len(e.srv.Runs()))
	}
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathFail(a.Run.ID), e.token,
		arp.FailRequest{DispatchToken: a.Run.DispatchToken, FailureReason: "cancelled_by_user"})
}

// §14: the run token is rejected once the run is terminal.
func TestConformanceRunTokenRejectedAfterTerminal(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	var self arp.RunSelf
	e.must(200, "GET", arp.PathSelf(a.Run.ID), a.RunToken.Value, nil, &self)
	if self.RunID != a.Run.ID || self.AgentID != agentID || self.Status != arp.StatusRunning {
		t.Fatalf("self: %+v", self)
	}
	if !strings.HasPrefix(a.RunToken.Value, arp.RunTokenPrefix) {
		t.Fatalf("run token prefix: %q", a.RunToken.Value)
	}
	e.must(200, "POST", arp.PathComplete(a.Run.ID), e.token,
		arp.CompleteRequest{DispatchToken: a.Run.DispatchToken}, nil)
	e.fails(401, arp.CodeTokenInvalid, "GET", arp.PathSelf(a.Run.ID), a.RunToken.Value, nil)
}

func TestRunTokenExpiry(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	e.clk.Advance(24*time.Hour + time.Second)
	e.fails(401, arp.CodeTokenExpired, "GET", arp.PathSelf(a.Run.ID), a.RunToken.Value, nil)
}

// §14: max_runs 0 assigns nothing.
func TestConformanceMaxRunsZero(t *testing.T) {
	e, agentID, _ := setup(t)
	id := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	var resp arp.ClaimResponse
	e.must(200, "POST", arp.PathClaim(e.daemonID), e.token, `{"max_runs":0}`, &resp)
	if len(resp.Runs) != 0 || resp.NextPollAfterMs != 30000 {
		t.Fatalf("claim: %+v", resp)
	}
	if e.state(id).Status != arp.StatusQueued {
		t.Fatal("run assigned")
	}
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathClaim(e.daemonID), e.token, `{"max_runs":33}`)
}

// §14: NUL bytes removed, including nested event fields and object keys.
func TestConformanceNULStripped(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	body := `{"dispatch_token":"` + a.Run.DispatchToken + `","events":[` +
		`{"seq":1,"type":"tool_start","call_id":"c\u00001","tool":"Ba\u0000sh",` +
		`"input":{"com\u0000mand":"ls\u0000 -la","nested":[{"x":"a\u0000b"}],"n":12345678901234}},` +
		`{"seq":2,"type":"permission","request":{"k":"v\u0000"},"decision":"allow"}]}`
	e.must(200, "POST", arp.PathEvents(a.Run.ID), e.token, body, nil)
	evs := e.srv.Events(a.Run.ID)
	if len(evs) != 2 {
		t.Fatalf("events: %d", len(evs))
	}
	for _, ev := range evs {
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), `\u0000`) {
			t.Fatalf("NUL survived: %s", raw)
		}
	}
	var input map[string]any
	if err := json.Unmarshal(evs[0].Input, &input); err != nil {
		t.Fatal(err)
	}
	if evs[0].CallID != "c1" || evs[0].Tool != "Bash" || input["command"] != "ls -la" {
		t.Fatalf("stripped badly: %+v %v", evs[0], input)
	}
	if !strings.Contains(string(evs[0].Input), "12345678901234") {
		t.Fatalf("number precision lost: %s", evs[0].Input)
	}
	// Top-level strings too.
	e.must(200, "POST", arp.PathComplete(a.Run.ID), e.token,
		`{"dispatch_token":"`+a.Run.DispatchToken+`","output":"fi\u0000ne","branch":"b\u0000r"}`, nil)
	if st := e.state(a.Run.ID); st.Output != "fine" || st.Branch != "br" {
		t.Fatalf("outcome: %+v", st)
	}
}
