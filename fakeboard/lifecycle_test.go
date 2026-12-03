package fakeboard_test

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/fakeboard"
)

// ---- state machine (README §5) ----

// Lesson 7 (empty output stays empty) is checked on the completed run.
func TestStateMachineCompareAndSet(t *testing.T) {
	e, agentID, rtID := setup(t)
	id := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	a := e.claim(1)[0]
	tok := a.Run.DispatchToken

	// complete and cancel-ack need running.
	e.fails(409, arp.CodeInvalidTransition, "POST", arp.PathComplete(id), e.token, arp.CompleteRequest{DispatchToken: tok})
	e.fails(409, arp.CodeInvalidTransition, "POST", arp.PathCancelAck(id), e.token, arp.CancelAckRequest{DispatchToken: tok})
	var lease arp.PrepareLeaseResponse
	e.must(200, "POST", arp.PathPrepareLease(id), e.token, arp.FencedRequest{DispatchToken: tok}, &lease)
	if want := e.clk.Now().Add(45 * time.Second); !lease.LeaseExpiresAt.Equal(want) {
		t.Fatalf("lease %v, want %v", lease.LeaseExpiresAt, want)
	}
	e.start(a, rtID)
	e.start(a, rtID) // repeated start after a lost response is fine
	e.fails(409, arp.CodeInvalidTransition, "POST", arp.PathPrepareLease(id), e.token, arp.FencedRequest{DispatchToken: tok})
	e.fails(409, arp.CodeInvalidTransition, "POST", arp.PathCancelAck(id), e.token, arp.CancelAckRequest{DispatchToken: tok})
	e.fails(409, arp.CodeStaleDispatch, "POST", arp.PathComplete(id), e.token, arp.CompleteRequest{DispatchToken: "dsp_nope"})

	e.must(200, "POST", arp.PathComplete(id), e.token, arp.CompleteRequest{
		DispatchToken: tok, Output: "", SessionID: strp("s"), Branch: strp("b"),
		Stats: &arp.Stats{DurationMs: 5, ToolCalls: 2},
	}, nil)
	e.fails(409, arp.CodeInvalidTransition, "POST", arp.PathStart(id), e.token,
		arp.StartRequest{DispatchToken: tok, RuntimeID: rtID})
	st := e.state(id)
	if st.Status != arp.StatusCompleted || st.Output != "" || st.SessionID != "s" || st.Branch != "b" || st.Stats.ToolCalls != 2 {
		t.Fatalf("state: %+v", st)
	}
}

func TestFailFromDispatched(t *testing.T) {
	e, agentID, _ := setup(t)
	id := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	a := e.claim(1)[0]
	e.must(200, "POST", arp.PathFail(id), e.token, arp.FailRequest{
		DispatchToken: a.Run.DispatchToken, FailureReason: arp.FailWorkspaceError, Message: "repo not linked",
	}, nil)
	if st := e.state(id); st.Status != arp.StatusFailed || st.Message != "repo not linked" {
		t.Fatalf("state: %+v", st)
	}
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathFail(id), e.token, arp.FailRequest{
		DispatchToken: a.Run.DispatchToken, FailureReason: arp.FailAgentError, Message: strings.Repeat("x", 4001),
	})
}

func TestStartCapabilities(t *testing.T) {
	e, agentID, rtID := setup(t)
	e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	a := e.claim(1)[0]
	e.caps = "arp.v1"
	e.fails(422, arp.CodeCapabilityRequired, "POST", arp.PathStart(a.Run.ID), e.token,
		arp.StartRequest{DispatchToken: a.Run.DispatchToken, RuntimeID: rtID})
	// Capabilities in the body are honoured too.
	e.must(200, "POST", arp.PathStart(a.Run.ID), e.token, arp.StartRequest{
		DispatchToken: a.Run.DispatchToken, RuntimeID: rtID, Capabilities: []string{arp.CapWorkspaceLocalWorktree},
	}, nil)
}

func TestStartRuntimeChecks(t *testing.T) {
	e, agentID, _ := setup(t)
	codex := e.register("claude", "codex")["codex"]
	e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	a := e.claim(1)[0]
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathStart(a.Run.ID), e.token,
		arp.StartRequest{DispatchToken: a.Run.DispatchToken, RuntimeID: codex})
	e.fails(403, arp.CodeRuntimeNotOwned, "POST", arp.PathStart(a.Run.ID), e.token,
		arp.StartRequest{DispatchToken: a.Run.DispatchToken, RuntimeID: "not-mine"})
}

// ---- cancellation (README §6.4) ----

func TestCancelRunning(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	var st arp.StatusResponse
	e.must(200, "GET", arp.PathStatus(a.Run.ID), e.token, nil, &st)
	if st.Status != arp.StatusRunning || st.CancelRequested {
		t.Fatalf("status: %+v", st)
	}
	e.srv.RequestCancel(a.Run.ID)
	e.must(200, "GET", arp.PathStatus(a.Run.ID), e.token, nil, &st)
	if st.Status != arp.StatusRunning || !st.CancelRequested {
		t.Fatalf("cancel_requested is a flag: %+v", st)
	}
	var ts arp.TerminalState
	e.must(200, "POST", arp.PathCancelAck(a.Run.ID), e.token, arp.CancelAckRequest{
		DispatchToken: a.Run.DispatchToken, Branch: strp("agent/x"), CleanupConfirmed: true,
	}, &ts)
	if ts.Status != arp.StatusCancelled {
		t.Fatalf("ack: %+v", ts)
	}
	e.must(200, "POST", arp.PathCancelAck(a.Run.ID), e.token, arp.CancelAckRequest{DispatchToken: a.Run.DispatchToken}, &ts)
	if !ts.AlreadyTerminal {
		t.Fatal("second ack not idempotent")
	}
	if s := e.state(a.Run.ID); s.Branch != "agent/x" || !s.CleanupConfirmed || len(e.srv.Runs()) != 1 {
		t.Fatalf("state: %+v", s)
	}
}

func TestCancelAckTimeout(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	e.srv.RequestCancel(a.Run.ID)
	e.clk.Advance(119 * time.Second)
	e.heartbeat([]string{rtID}, a.Run.ID)
	e.srv.Sweep()
	if e.state(a.Run.ID).Status != arp.StatusRunning {
		t.Fatal("cancelled too early")
	}
	e.clk.Advance(2 * time.Second)
	e.srv.Sweep()
	if e.state(a.Run.ID).Status != arp.StatusCancelled {
		t.Fatal("not cancelled after cancel_ack_timeout_s")
	}
	// The next heartbeat asks the daemon to stop it.
	hb := e.heartbeat([]string{rtID}, a.Run.ID)
	if len(hb.Commands) != 1 || hb.Commands[0].Type != arp.CmdStopRun || hb.Commands[0].RunID != a.Run.ID {
		t.Fatalf("commands: %+v", hb.Commands)
	}
}

func TestCancelBeforeStart(t *testing.T) {
	e, agentID, rtID := setup(t)
	q := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("q")})
	e.srv.RequestCancel(q)
	if e.state(q).Status != arp.StatusCancelled {
		t.Fatal("queued run not cancelled")
	}
	d := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("d")})
	a := e.claim(1)[0]
	e.srv.RequestCancel(d)
	e.fails(409, arp.CodeInvalidTransition, "POST", arp.PathStart(d), e.token,
		arp.StartRequest{DispatchToken: a.Run.DispatchToken, RuntimeID: rtID})
	f := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("f"), FireAt: e.clk.Now().Add(time.Hour)})
	e.srv.RequestCancel(f)
	if e.state(f).Status != arp.StatusCancelled {
		t.Fatal("deferred run not cancelled")
	}
}

// ---- claim (README §6.3) ----

func TestClaimPriorityThenAge(t *testing.T) {
	e, _, _ := setup(t)
	agentID := e.srv.CreateAgent(fakeboard.AgentSpec{DaemonID: e.daemonID, Provider: "claude", Concurrency: 10})
	old := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("1")})
	newer := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("2")})
	urgent := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("3"), Priority: 5})
	runs := e.claim(2)
	if len(runs) != 2 || runs[0].Run.ID != urgent || runs[1].Run.ID != old {
		t.Fatalf("order: %v", runs)
	}
	if runs := e.claim(5); len(runs) != 1 || runs[0].Run.ID != newer {
		t.Fatalf("partial batch: %v", runs)
	}
}

func TestClaimAgentConcurrencyAndSameSubject(t *testing.T) {
	e, agentID, rtID := setup(t)
	a1 := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	a2 := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s2")})
	if runs := e.claim(5); len(runs) != 1 || runs[0].Run.ID != a1 {
		t.Fatalf("agent concurrency 1: %d runs", len(runs))
	}

	wide := e.srv.CreateAgent(fakeboard.AgentSpec{DaemonID: e.daemonID, Provider: "claude", Concurrency: 5})
	w1 := e.srv.Enqueue(fakeboard.RunSpec{AgentID: wide, Subject: subject("x")})
	w2 := e.srv.Enqueue(fakeboard.RunSpec{AgentID: wide, Subject: subject("x")})
	w3 := e.srv.Enqueue(fakeboard.RunSpec{AgentID: wide, Subject: arp.Subject{Type: "bug", ID: "x"}})
	runs := e.claim(5)
	if len(runs) != 2 || runs[0].Run.ID != w1 || runs[1].Run.ID != w3 {
		t.Fatalf("same subject exclusion: %+v", runs)
	}
	if e.state(w2).Status != arp.StatusQueued || e.state(a2).Status != arp.StatusQueued {
		t.Fatal("excluded runs must stay queued")
	}
	e.start(runs[0], rtID)
	e.must(200, "POST", arp.PathComplete(w1), e.token, arp.CompleteRequest{DispatchToken: runs[0].Run.DispatchToken}, nil)
	if runs := e.claim(5); len(runs) != 1 || runs[0].Run.ID != w2 {
		t.Fatalf("after completion: %+v", runs)
	}
}

func TestClaimRuntimeAndDaemonLimits(t *testing.T) {
	e, _, _ := setup(t, func(o *fakeboard.Options) {
		o.RuntimeConcurrency = 2
		o.Config.MaxConcurrentRuns = 3
	})
	codex := e.register("claude", "codex")["codex"]
	a := e.srv.CreateAgent(fakeboard.AgentSpec{DaemonID: e.daemonID, Provider: "claude", Concurrency: 10})
	b := e.srv.CreateAgent(fakeboard.AgentSpec{DaemonID: e.daemonID, Provider: "codex", Concurrency: 10})
	for i := range 3 {
		e.srv.Enqueue(fakeboard.RunSpec{AgentID: a, Subject: subject(fmt.Sprint("a", i))})
		e.srv.Enqueue(fakeboard.RunSpec{AgentID: b, Subject: subject(fmt.Sprint("b", i))})
	}
	runs := e.claim(10)
	if len(runs) != 3 {
		t.Fatalf("daemon limit: %d", len(runs))
	}
	perAgent := map[string]int{}
	for _, r := range runs {
		perAgent[r.Agent.ID]++
	}
	if perAgent[a] > 2 || perAgent[b] > 2 {
		t.Fatalf("runtime limit: %v", perAgent)
	}
	// runtime_ids restricts the claim; a foreign runtime is 403.
	var resp arp.ClaimResponse
	e.must(200, "POST", arp.PathClaim(e.daemonID), e.token, arp.ClaimRequest{MaxRuns: 5, RuntimeIDs: []string{codex}}, &resp)
	e.fails(403, arp.CodeRuntimeNotOwned, "POST", arp.PathClaim(e.daemonID), e.token,
		arp.ClaimRequest{MaxRuns: 1, RuntimeIDs: []string{"someone-else"}})
}

func TestClaimRequiresFreshRuntimeAndBinding(t *testing.T) {
	e, agentID, rtID := setup(t)
	id := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	e.clk.Advance(151 * time.Second)
	if runs := e.claim(1); len(runs) != 0 {
		t.Fatal("claimed on a stale runtime")
	}
	if rts := e.srv.Runtimes(e.daemonID); len(rts) != 1 || rts[0].Fresh {
		t.Fatalf("runtimes: %+v", rts)
	}
	e.heartbeat([]string{rtID})
	e.srv.BindAgent(agentID, e.daemonID, "codex")
	if runs := e.claim(1); len(runs) != 0 {
		t.Fatal("claimed for an agent no longer bound to the runtime")
	}
	e.srv.BindAgent(agentID, e.daemonID, "claude")
	runs := e.claim(1)
	if len(runs) != 1 || runs[0].Run.ID != id {
		t.Fatal("not claimed after rebinding")
	}
	a := runs[0]
	if a.Agent.Provider != "claude" || a.Brief.SHA256 == "" || a.Workspace.Repos == nil || a.Limits.IdleTimeoutS != 7200 ||
		!strings.HasPrefix(a.RunToken.Value, arp.RunTokenPrefix) || a.Run.Subject.ID != "s1" {
		t.Fatalf("assignment: %+v", a)
	}
}

func TestClaimUnregisteredDaemon(t *testing.T) {
	e := newEnv(t)
	e.fails(404, arp.CodeNotFound, "POST", arp.PathClaim(e.daemonID), e.token, arp.ClaimRequest{MaxRuns: 1})
	e.fails(404, arp.CodeNotFound, "POST", arp.PathHeartbeat(e.daemonID), e.token, arp.HeartbeatRequest{})
}

// ---- sweeper (README §11) ----

func TestDispatchTimeoutWithLeaseRenewals(t *testing.T) {
	e, agentID, rtID := setup(t)
	id := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	a := e.claim(1)[0]
	for range 20 { // 300 s of lease renewals every 15 s, runtime alive
		e.clk.Advance(15 * time.Second)
		e.heartbeat([]string{rtID}, id)
		if e.state(id).Status != arp.StatusDispatched {
			break
		}
		e.must(200, "POST", arp.PathPrepareLease(id), e.token, arp.FencedRequest{DispatchToken: a.Run.DispatchToken}, nil)
		e.srv.Sweep()
	}
	e.srv.Sweep()
	st := e.state(id)
	if st.Status != arp.StatusFailed || st.FailureReason != arp.FailDispatchTimeout {
		t.Fatalf("state: %+v", st)
	}
	if runs := e.srv.Runs(); len(runs) != 2 || runs[1].Status != arp.StatusQueued || runs[1].Attempt != 2 {
		t.Fatalf("retry: %+v", runs)
	}
}

// README §11: a running run is never closed by the clock while its runtime
// heartbeats.
func TestRunningNeverKilledWhileHeartbeating(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	for range 200 { // 50 minutes
		e.clk.Advance(15 * time.Second)
		e.heartbeat([]string{rtID}, a.Run.ID)
		e.srv.Sweep()
	}
	if st := e.state(a.Run.ID); st.Status != arp.StatusRunning {
		t.Fatalf("running run closed by the clock: %+v", st)
	}
}

func TestRuntimeOfflineGraceAndDeferredRetry(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	e.must(204, "PUT", arp.PathSession(a.Run.ID), e.token, arp.SessionRequest{DispatchToken: a.Run.DispatchToken, SessionID: "sess"}, nil)

	e.clk.Advance(3*time.Hour - time.Second)
	e.srv.Sweep()
	if e.state(a.Run.ID).Status != arp.StatusRunning {
		t.Fatal("failed before reconnect_grace_s")
	}
	e.clk.Advance(time.Second)
	e.srv.Sweep()
	st := e.state(a.Run.ID)
	if st.Status != arp.StatusFailed || st.FailureReason != arp.FailRuntimeOffline {
		t.Fatalf("state: %+v", st)
	}
	runs := e.srv.Runs()
	if len(runs) != 2 || runs[1].Status != arp.StatusDeferred {
		t.Fatalf("retry must be deferred: %+v", runs)
	}
	// Late events after the grace window are rejected.
	e.clk.Advance(61 * time.Second)
	e.fails(409, arp.CodeInvalidTransition, "POST", arp.PathEvents(a.Run.ID), e.token,
		arp.EventsRequest{DispatchToken: a.Run.DispatchToken, Events: []arp.Event{{Seq: 1, Type: arp.EventText}}})

	// The runtime comes back: the heartbeat promotes the retry.
	hb := e.heartbeat([]string{rtID}, a.Run.ID)
	if len(hb.Commands) != 1 || hb.Commands[0].Type != arp.CmdStopRun {
		t.Fatalf("stop_run expected: %+v", hb.Commands)
	}
	retry := e.claim(1)
	if len(retry) != 1 || retry[0].Resume == nil || !retry[0].Resume.Expected || *retry[0].Resume.SessionID != "sess" {
		t.Fatalf("retry: %+v", retry)
	}
}

func TestDeferredPromotion(t *testing.T) {
	e, agentID, rtID := setup(t)
	id := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1"), FireAt: e.clk.Now().Add(time.Minute)})
	if e.state(id).Status != arp.StatusDeferred || len(e.claim(1)) != 0 {
		t.Fatal("deferred run claimable")
	}
	e.clk.Advance(time.Minute)
	e.heartbeat([]string{rtID})
	e.srv.Sweep()
	if e.state(id).Status != arp.StatusQueued {
		t.Fatal("not promoted")
	}
}

func TestDeregisterMakesRuntimeStale(t *testing.T) {
	e, agentID, rtID := setup(t)
	e.must(204, "POST", arp.PathDeregister(e.daemonID), e.token, nil, nil)
	e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	if len(e.claim(1)) != 0 {
		t.Fatal("claimed after deregister")
	}
	e.heartbeat([]string{rtID})
	if len(e.claim(1)) != 1 {
		t.Fatal("not claimed after heartbeat")
	}
}

// ---- events, usage, session (README §8) ----

func TestLateEventGrace(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	e.must(200, "POST", arp.PathComplete(a.Run.ID), e.token, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken}, nil)
	ev := func(seq int64) arp.EventsRequest {
		return arp.EventsRequest{DispatchToken: a.Run.DispatchToken, Events: []arp.Event{{Seq: seq, Type: arp.EventTurnEnd}}}
	}
	usage := arp.UsageRequest{DispatchToken: a.Run.DispatchToken, Usage: []arp.Usage{{Provider: "claude", Model: "m", Input: 1}}}
	e.clk.Advance(60 * time.Second)
	e.must(200, "POST", arp.PathEvents(a.Run.ID), e.token, ev(1), nil)
	e.must(204, "PUT", arp.PathUsage(a.Run.ID), e.token, usage, nil)
	e.clk.Advance(time.Second)
	e.fails(409, arp.CodeInvalidTransition, "POST", arp.PathEvents(a.Run.ID), e.token, ev(2))
	e.fails(409, arp.CodeInvalidTransition, "PUT", arp.PathUsage(a.Run.ID), e.token, usage)
}

func TestEventLimitsAndTimestamps(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	tok := a.Run.DispatchToken
	big := make([]arp.Event, 501)
	for i := range big {
		big[i] = arp.Event{Seq: int64(i + 1), Type: arp.EventText}
	}
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathEvents(a.Run.ID), e.token, arp.EventsRequest{DispatchToken: tok, Events: big})
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathEvents(a.Run.ID), e.token,
		arp.EventsRequest{DispatchToken: tok, Events: []arp.Event{{Seq: 1, Type: arp.EventText, Content: strings.Repeat("x", 64<<10+1)}}})
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathEvents(a.Run.ID), e.token,
		arp.EventsRequest{DispatchToken: tok, Events: []arp.Event{{Seq: 0, Type: arp.EventText}}})
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathEvents(a.Run.ID), e.token,
		arp.EventsRequest{DispatchToken: tok, Events: []arp.Event{{Seq: 1, Type: arp.EventError, Detail: strings.Repeat("d", 64<<10+1)}}})
	huge := make([]arp.Event, 20)
	for i := range huge {
		huge[i] = arp.Event{Seq: int64(i + 1), Type: arp.EventText, Content: strings.Repeat("y", 60<<10)}
	}
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathEvents(a.Run.ID), e.token, arp.EventsRequest{DispatchToken: tok, Events: huge})

	now := e.clk.Now()
	observed := now.Add(-time.Minute)
	e.must(200, "POST", arp.PathEvents(a.Run.ID), e.token, arp.EventsRequest{DispatchToken: tok, Events: []arp.Event{
		{Seq: 1, At: arp.NewTime(observed), Type: arp.EventText},
		{Seq: 2, At: arp.NewTime(observed), Type: arp.EventText, Raw: []byte(`{"x":1}`)},
	}}, nil)
	// One implausible "at" → receipt time for the whole batch.
	e.must(200, "POST", arp.PathEvents(a.Run.ID), e.token, arp.EventsRequest{DispatchToken: tok, Events: []arp.Event{
		{Seq: 3, At: arp.NewTime(observed), Type: arp.EventText},
		{Seq: 4, At: arp.NewTime(now.Add(11 * time.Minute)), Type: arp.EventText},
	}}, nil)
	evs := e.srv.Events(a.Run.ID)
	if !evs[0].At.Equal(observed) || !evs[2].At.Equal(now) || !evs[3].At.Equal(now) {
		t.Fatalf("at: %v %v %v", evs[0].At, evs[2].At, evs[3].At)
	}
	if evs[1].Raw != nil {
		t.Fatal("raw stored without events.raw")
	}
}

// README §10: unknown event types are discarded and counted as accepted;
// error events keep their detail.
func TestUnknownEventTypesAndDetail(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	var resp arp.EventsResponse
	e.must(200, "POST", arp.PathEvents(a.Run.ID), e.token, arp.EventsRequest{DispatchToken: a.Run.DispatchToken, Events: []arp.Event{
		{Seq: 1, Type: "future_kind", Content: "x"},
		{Seq: 2, Type: arp.EventError, Message: "boom", Detail: "stack\u0000trace"},
	}}, &resp)
	if resp != (arp.EventsResponse{Accepted: 2}) {
		t.Fatalf("response: %+v", resp)
	}
	evs := e.srv.Events(a.Run.ID)
	if len(evs) != 1 || evs[0].Seq != 2 || evs[0].Detail != "stacktrace" {
		t.Fatalf("events: %+v", evs)
	}
	e.must(200, "POST", arp.PathEvents(a.Run.ID), e.token,
		`{"dispatch_token":"`+a.Run.DispatchToken+`","events":[{"seq":3,"type":"error","message":"m","detail":"a\u0000b"}]}`, nil)
	if evs := e.srv.Events(a.Run.ID); evs[1].Detail != "ab" {
		t.Fatalf("detail NUL: %q", evs[1].Detail)
	}
}

// README §11: after a quarantined complete (rejected permanently), the
// daemon's synthetic fail(agent_error) is processed normally.
func TestSyntheticFailAfterRejectedComplete(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	complete := arp.CompleteRequest{DispatchToken: a.Run.DispatchToken, Output: "done"}
	e.srv.FailNext("POST", arp.PathComplete(a.Run.ID), 400, arp.CodeInvalidRequest, 3)
	for range 3 {
		e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathComplete(a.Run.ID), e.token, complete)
	}
	var ts arp.TerminalState
	e.must(200, "POST", arp.PathFail(a.Run.ID), e.token, arp.FailRequest{
		DispatchToken: a.Run.DispatchToken, FailureReason: arp.FailAgentError, Message: "complete quarantined",
	}, &ts)
	st := e.state(a.Run.ID)
	if ts.Status != arp.StatusFailed || ts.AlreadyTerminal || st.FailureReason != arp.FailAgentError || st.Output != "" {
		t.Fatalf("fail: %+v %+v", ts, st)
	}
	if len(e.srv.Runs()) != 1 {
		t.Fatal("agent_error must not retry")
	}
}

func TestEventsReplay(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	var evs []arp.Event
	for i := 1; i <= 7; i++ {
		if i == 4 {
			continue
		}
		evs = append(evs, arp.Event{Seq: int64(i), Type: arp.EventText})
	}
	e.must(200, "POST", arp.PathEvents(a.Run.ID), e.token, arp.EventsRequest{DispatchToken: a.Run.DispatchToken, Events: evs}, nil)
	var page arp.EventsPage
	e.must(200, "GET", arp.PathEvents(a.Run.ID)+"?after_seq=1&limit=3", e.token, nil, &page)
	if len(page.Events) != 3 || page.Events[0].Seq != 2 || page.Events[2].Seq != 5 || page.NextAfterSeq == nil || *page.NextAfterSeq != 5 {
		t.Fatalf("page 1: %+v", page)
	}
	page = arp.EventsPage{}
	e.must(200, "GET", arp.PathEvents(a.Run.ID)+"?after_seq=5&limit=3", e.token, nil, &page)
	if len(page.Events) != 2 || page.NextAfterSeq != nil {
		t.Fatalf("page 2: %+v", page)
	}
	e.fails(400, arp.CodeInvalidRequest, "GET", arp.PathEvents(a.Run.ID)+"?limit=1001", e.token, nil)
}

func TestSessionPin(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	e.must(204, "PUT", arp.PathSession(a.Run.ID), e.token, arp.SessionRequest{DispatchToken: a.Run.DispatchToken, SessionID: "s-1"}, nil)
	e.fails(409, arp.CodeStaleDispatch, "PUT", arp.PathSession(a.Run.ID), e.token, arp.SessionRequest{DispatchToken: "x", SessionID: "s-2"})
	if e.state(a.Run.ID).SessionID != "s-1" {
		t.Fatal("session not pinned")
	}
}

// ---- heartbeat (README §6.2) ----

func TestHeartbeatCommands(t *testing.T) {
	e, _, rtID := setup(t)
	e.srv.QueueCommand(e.daemonID, arp.Command{Type: arp.CmdUpdateAvailable, Version: "1.2.3", URL: "https://example.com/u", Signature: "sig"})
	hb := e.heartbeat([]string{rtID}, "unknown-run")
	if len(hb.Commands) != 1 || hb.Commands[0].Version != "1.2.3" {
		t.Fatalf("commands: %+v", hb.Commands)
	}
	if len(hb.ServerCapabilities) != 3 || hb.ServerTime.IsZero() {
		t.Fatalf("heartbeat: %+v", hb)
	}
	if hb := e.heartbeat([]string{rtID}); len(hb.Commands) != 0 {
		t.Fatal("commands delivered twice")
	}
	e.fails(403, arp.CodeRuntimeNotOwned, "POST", arp.PathHeartbeat(e.daemonID), e.token,
		arp.HeartbeatRequest{Runtimes: []arp.HeartbeatRuntime{{ID: "foreign", Status: arp.RuntimeAvailable}}})
}

func TestRegisterUpsertAndConfig(t *testing.T) {
	e := newEnv(t, func(o *fakeboard.Options) { o.Config.HeartbeatIntervalS = 5 })
	agentID := e.srv.CreateAgent(fakeboard.AgentSpec{DaemonID: e.daemonID, Provider: "claude"})
	_ = agentID
	var resp arp.RegisterResponse
	req := arp.RegisterRequest{DaemonID: e.daemonID, DeviceName: "x", Runtimes: []arp.RuntimeReport{
		{Provider: "claude", Version: "2", Status: arp.RuntimeAvailable},
		{Provider: "acp:opencode", Version: "1", Status: arp.RuntimeUnavailable, UnavailableReason: strp("not_authenticated")},
	}}
	e.must(200, "POST", arp.PathDaemonsRegister, e.token, req, &resp)
	var again arp.RegisterResponse
	e.must(200, "POST", arp.PathDaemonsRegister, e.token, req, &again)
	if resp.Daemon.ID != e.daemonID || len(resp.Runtimes) != 2 || resp.Runtimes[0].ID != again.Runtimes[0].ID {
		t.Fatalf("register: %+v / %+v", resp, again)
	}
	if resp.Config.HeartbeatIntervalS != 5 || resp.Config.RuntimeStaleAfterS != 150 || resp.Config.Wake.KeepaliveS != 25 {
		t.Fatalf("config: %+v", resp.Config)
	}
	if resp.Runtimes[1].UnavailableReason == nil || *resp.Runtimes[1].UnavailableReason != "not_authenticated" {
		t.Fatalf("runtime: %+v", resp.Runtimes[1])
	}
	req.DaemonID = "someone-else"
	e.fails(403, arp.CodeForbidden, "POST", arp.PathDaemonsRegister, e.token, req)
}

// Lesson 24: recover-orphans kills live runs, so a re-registration alone
// (profile change, new runtime) must never touch active runs.
func TestLesson24ReRegisterKeepsActiveRuns(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s2")})
	e.register("claude", "codex")
	if st := e.state(a.Run.ID); st.Status != arp.StatusRunning {
		t.Fatalf("re-register touched an active run: %+v", st)
	}
	e.must(200, "POST", arp.PathComplete(a.Run.ID), e.token, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken}, nil)
}

// ---- authentication (README §3, §4, §7) ----

func TestAuthFailures(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	hb := arp.HeartbeatRequest{}

	e.fails(401, arp.CodeTokenInvalid, "POST", arp.PathHeartbeat(e.daemonID), "", hb)
	e.fails(401, arp.CodeTokenInvalid, "POST", arp.PathHeartbeat(e.daemonID), "dvt_unknown", hb)
	e.fails(401, arp.CodeTokenInvalid, "POST", arp.PathHeartbeat(e.daemonID), a.RunToken.Value, hb)
	e.fails(401, arp.CodeTokenInvalid, "GET", arp.PathStatus(a.Run.ID), a.RunToken.Value, nil)
	e.fails(401, arp.CodeTokenInvalid, "GET", arp.PathSelf(a.Run.ID), e.token, nil)

	other := e.srv.AddDevice("0193a000-0000-7000-8000-000000000002")
	e.fails(403, arp.CodeForbidden, "POST", arp.PathHeartbeat(e.daemonID), other, hb)
	e.fails(404, arp.CodeNotFound, "GET", arp.PathStatus(a.Run.ID), other, nil)
	e.fails(404, arp.CodeNotFound, "GET", arp.PathStatus("nope"), e.token, nil)

	e.caps = ""
	st, p := e.call("POST", arp.PathHeartbeat(e.daemonID), e.token, hb, nil)
	if st != 200 {
		t.Fatalf("empty ARP-Capabilities header is allowed: %d %s", st, p.Code)
	}
	e.caps = testCaps

	// Missing ARP-Client header.
	req := newRawRequest(t, e, "POST", arp.PathHeartbeat(e.daemonID), `{"runtimes":[],"active_run_ids":[]}`)
	req.Header.Del(arp.HeaderClient)
	if resp := doRaw(t, req); resp != 400 {
		t.Fatalf("missing ARP-Client: %d", resp)
	}

	// Expired and revoked device tokens.
	e.srv.SetDeviceTokenExpiry(other, e.clk.Now())
	e.fails(401, arp.CodeTokenExpired, "POST", arp.PathHeartbeat(e.daemonID), other, hb)
	e.must(204, "POST", arp.PathTokensRevoke, e.token, nil, nil)
	e.fails(401, arp.CodeTokenInvalid, "POST", arp.PathHeartbeat(e.daemonID), e.token, hb)
	// Running runs keep their run token.
	e.must(200, "GET", arp.PathSelf(a.Run.ID), a.RunToken.Value, nil, nil)

	e.fails(404, arp.CodeNotFound, "GET", arp.BasePath+"/nope", e.token, nil)
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathClaim(e.daemonID), e.srv.AddDevice(e.daemonID), `{"max_runs":`)
}

func TestTokenRenew(t *testing.T) {
	e := newEnv(t)
	var dt arp.DeviceToken
	e.must(200, "POST", arp.PathTokensRenew, e.token, nil, &dt)
	if dt.Value != "" || !dt.ExpiresAt.Equal(e.clk.Now().Add(90*24*time.Hour)) {
		t.Fatalf("renew far from expiry: %+v", dt)
	}
	e.clk.Advance(84 * 24 * time.Hour)
	e.must(200, "POST", arp.PathTokensRenew, e.token, nil, &dt)
	if !dt.ExpiresAt.Equal(e.clk.Now().Add(90 * 24 * time.Hour)) {
		t.Fatalf("not extended: %+v", dt)
	}
}

func TestPairExchange(t *testing.T) {
	e := newEnv(t)
	verifier := strings.Repeat("v", 43)
	code := e.srv.NewPairingCode()
	daemonID := "0193a000-0000-7000-8000-000000000009"
	req := arp.PairExchangeRequest{Code: code, CodeVerifier: verifier, DaemonID: daemonID, DeviceName: "mac"}
	var dt arp.DeviceToken
	e.must(200, "POST", arp.PathPairExchange, "", req, &dt)
	if !strings.HasPrefix(dt.Value, arp.DeviceTokenPrefix) {
		t.Fatalf("token: %q", dt.Value)
	}
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathPairExchange, "", req) // used once
	e.daemonID, e.token = daemonID, dt.Value
	e.register()

	req.Code = e.srv.NewPairingCode()
	e.clk.Advance(121 * time.Second)
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathPairExchange, "", req) // expired

	req.Code = e.srv.NewPairingCode()
	req.CodeVerifier = "short"
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathPairExchange, "", req)

	sum := sha256.Sum256([]byte(verifier))
	req.Code = e.srv.NewPairingCodeS256(base64.RawURLEncoding.EncodeToString(sum[:]))
	req.CodeVerifier = strings.Repeat("w", 43)
	e.fails(400, arp.CodeInvalidRequest, "POST", arp.PathPairExchange, "", req)
	req.Code = e.srv.NewPairingCodeS256(base64.RawURLEncoding.EncodeToString(sum[:]))
	req.CodeVerifier = verifier
	e.must(200, "POST", arp.PathPairExchange, "", req, nil)
}

func TestSkillNotFound(t *testing.T) {
	e := newEnv(t)
	e.fails(404, arp.CodeNotFound, "GET", arp.PathSkill(strings.Repeat("a", 64)), e.token, nil)
}

func TestFaultInjection(t *testing.T) {
	e, agentID, rtID := setup(t)
	a := running(e, agentID, rtID, "s1")
	req := arp.CompleteRequest{DispatchToken: a.Run.DispatchToken}
	e.srv.FailNext("POST", arp.PathComplete(a.Run.ID), 503, "", 1)
	e.fails(503, "", "POST", arp.PathComplete(a.Run.ID), e.token, req)
	e.srv.FailNext("POST", arp.PathComplete(a.Run.ID), 409, arp.CodeStaleDispatch, 2)
	e.fails(409, arp.CodeStaleDispatch, "POST", arp.PathComplete(a.Run.ID), e.token, req)
	e.fails(409, arp.CodeStaleDispatch, "POST", arp.PathComplete(a.Run.ID), e.token, req)
	e.must(200, "POST", arp.PathComplete(a.Run.ID), e.token, req, nil)
}
