package conformance_test

import (
	"slices"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/client"
)

// README §6.1/§6.2: heartbeat before registration → 404 (re-register).
// Lesson 32: commands are level-triggered, repeated after a lost response
// until their condition clears (refresh_runtimes: next register;
// update_available: ARP-Client reports the version); unknown types pass
// through for the caller to ignore; an active run the server considers
// terminal brings stop_run.
func TestHeartbeatCommands(t *testing.T) {
	ctx := ctxT(t)
	h := newHarness(t)
	c := h.client()
	hb := func(active ...string) arp.HeartbeatResponse {
		t.Helper()
		resp, err := c.Heartbeat(ctx, arp.HeartbeatRequest{ActiveRunIDs: active})
		if err != nil {
			t.Fatalf("heartbeat: %v", err)
		}
		return resp
	}
	types := func(resp arp.HeartbeatResponse) []string {
		var out []string
		for _, cmd := range resp.Commands {
			out = append(out, cmd.Type)
		}
		return out
	}

	if _, err := c.Heartbeat(ctx, arp.HeartbeatRequest{}); !client.IsNotFound(err) {
		t.Fatalf("heartbeat before register: %v, want 404", err)
	}
	rtID, _ := h.register(c)
	agentID := h.agent(4)

	h.fb.QueueCommand(daemonID, arp.Command{Type: arp.CmdRefreshRuntimes})
	h.fb.QueueCommand(daemonID, arp.Command{Type: arp.CmdUpdateAvailable, Version: "9.9.9", URL: "https://example.com/u", Signature: "sig"})
	h.fb.QueueCommand(daemonID, arp.Command{Type: "future_command"})

	// The first response is lost on the way back: nothing is lost.
	h.loseResponses("POST", arp.PathHeartbeat(daemonID), 1)
	_, _ = c.Heartbeat(ctx, arp.HeartbeatRequest{})
	resp := hb()
	if !resp.ServerTime.Equal(h.clk.Now()) || len(resp.ServerCapabilities) == 0 {
		t.Fatalf("heartbeat: %+v", resp)
	}
	want := []string{arp.CmdRefreshRuntimes, arp.CmdUpdateAvailable, "future_command"}
	if got := types(resp); !slices.Equal(got, want) {
		t.Fatalf("commands after a lost response: %v, want %v", got, want)
	}
	if u := resp.Commands[1]; u.Version != "9.9.9" || u.URL == "" || u.Signature != "sig" {
		t.Fatalf("update_available: %+v", u)
	}
	if got := types(hb()); !slices.Equal(got, want) {
		t.Fatalf("commands repeated: %v, want %v", got, want)
	}
	// register clears refresh_runtimes.
	h.register(c)
	if got := types(hb()); !slices.Equal(got, want[1:]) {
		t.Fatalf("after register: %v", got)
	}
	// A daemon reporting version 9.9.9 clears update_available.
	updated := h.client(func(o *client.Options) { o.ClientName = client.ClientString("agentd-conformance", "9.9.9") })
	if _, err := updated.Heartbeat(ctx, arp.HeartbeatRequest{}); err != nil {
		t.Fatal(err)
	}
	if got := types(hb()); !slices.Equal(got, want[2:]) {
		t.Fatalf("after the update: %v", got)
	}
	h.fb.WithdrawCommand(daemonID, arp.Command{Type: "future_command"})

	// One run still running, one completed, one cancelled by the sweeper:
	// the daemon reports all three as active.
	live := h.running(c, agentID, rtID, "live")
	done := h.running(c, agentID, rtID, "done")
	gone := h.running(c, agentID, rtID, "gone")
	if _, err := c.Complete(ctx, done.Run.ID, arp.CompleteRequest{DispatchToken: done.Run.DispatchToken}); err != nil {
		t.Fatal(err)
	}
	h.fb.RequestCancel(gone.Run.ID)
	h.clk.Advance(121 * time.Second)
	if _, err := c.Heartbeat(ctx, arp.HeartbeatRequest{Runtimes: []arp.HeartbeatRuntime{{ID: rtID, Status: arp.RuntimeAvailable}}}); err != nil {
		t.Fatal(err)
	}
	h.fb.Sweep()

	resp = hb(live.Run.ID, done.Run.ID, gone.Run.ID)
	stops := map[string]bool{}
	for _, cmd := range resp.Commands {
		if cmd.Type == arp.CmdStopRun {
			stops[cmd.RunID] = true
		}
	}
	if len(stops) != 2 || !stops[done.Run.ID] || !stops[gone.Run.ID] {
		t.Fatalf("stop_run for terminal runs only: %+v", resp.Commands)
	}
	// stop_run is repeated while the daemon lists the run, then stops.
	if again := hb(live.Run.ID, done.Run.ID); len(again.Commands) != 1 || again.Commands[0].RunID != done.Run.ID {
		t.Fatalf("stop_run repeated: %+v", again.Commands)
	}
	if again := hb(live.Run.ID); len(again.Commands) != 0 {
		t.Fatalf("stop_run after the run left active_run_ids: %+v", again.Commands)
	}
	if s := h.state(live.Run.ID); s.Status != arp.StatusRunning {
		t.Fatalf("live run: %s", s.Status)
	}
}

// README §3: a runtime of another daemon in the heartbeat → 403
// runtime_not_owned, which the client classifies as forbidden with that code
// (drop the runtime, re-register).
func TestHeartbeatRuntimeNotOwned(t *testing.T) {
	ctx := ctxT(t)
	h := newHarness(t)
	c := h.client()
	h.register(c)
	other := h.client(func(o *client.Options) { o.Token = h.fb.AddDevice(otherID); o.DaemonID = otherID })
	otherRT, _ := h.register(other)
	_, err := c.Heartbeat(ctx, arp.HeartbeatRequest{Runtimes: []arp.HeartbeatRuntime{{ID: otherRT, Status: arp.RuntimeAvailable}}})
	if client.KindOf(err) != client.KindForbidden || problemCode(err) != arp.CodeRuntimeNotOwned {
		t.Fatalf("heartbeat with a foreign runtime: %v", err)
	}
}
