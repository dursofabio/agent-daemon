package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/client"
	"github.com/dursofabio/agent-daemon/fakeboard"
)

// wakeClientOpts uses real waits (an immediate After would make the
// reconnection loop spin) with millisecond backoffs.
func wakeClientOpts(o *client.Options) { o.After = time.After }

// wakeRun runs RunWake in the background and collects messages.
type wakeRun struct {
	msgs chan arp.WakeMessage
	done chan error

	mu     sync.Mutex
	readys int
}

func startWake(t *testing.T, c *client.Client, caps []string) *wakeRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := &wakeRun{msgs: make(chan arp.WakeMessage, 64), done: make(chan error, 1)}
	go func() {
		w.done <- c.RunWake(ctx, client.WakeOptions{
			ServerCapabilities: caps,
			Keepalive:          25 * time.Millisecond, // dead after 50 ms of silence
			MinBackoff:         5 * time.Millisecond,
			MaxBackoff:         20 * time.Millisecond,
			OnMessage: func(m arp.WakeMessage) {
				if m.Event == arp.WakeReady {
					w.mu.Lock()
					w.readys++
					w.mu.Unlock()
				}
				w.msgs <- m
			},
		})
	}()
	// Runs before the fake's Close and the HTTP server's Close (LIFO).
	t.Cleanup(func() {
		cancel()
		<-w.done
	})
	return w
}

func (w *wakeRun) next(t *testing.T) arp.WakeMessage {
	t.Helper()
	select {
	case m := <-w.msgs:
		return m
	case err := <-w.done:
		t.Fatalf("RunWake returned: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("no wake message")
	}
	return arp.WakeMessage{}
}

func (w *wakeRun) expect(t *testing.T, event string) arp.WakeMessage {
	t.Helper()
	m := w.next(t)
	if m.Event != event {
		t.Fatalf("wake message %q (%s), want %q", m.Event, m.Data, event)
	}
	return m
}

func (w *wakeRun) readyCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.readys
}

// wakeRequests returns the recorded wake requests.
func (h *harness) wakeRequests() []recorded {
	var out []recorded
	for _, r := range h.requests() {
		if r.Path == arp.PathWake(daemonID) {
			out = append(out, r)
		}
	}
	return out
}

func isWebSocket(r recorded) bool { return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") }

func withCaps(caps ...string) func(*fakeboard.Options) {
	return func(o *fakeboard.Options) { o.Capabilities = caps }
}

// README §9: transport selection from the server_capabilities of register
// (SSE preferred), ready first, then run.available after an enqueue; the
// claim itself goes through HTTP. Lesson 25: queued is published first.
func TestWakeTransportSelection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		caps   []string
		wantWS bool
	}{
		{"both-prefers-sse", []string{arp.CapV1, arp.CapWakeWebSocket, arp.CapWakeSSE}, false},
		{"sse-only", []string{arp.CapV1, arp.CapWakeSSE}, false},
		{"websocket-only", []string{arp.CapV1, arp.CapWakeWebSocket}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var published atomic.Bool
			h := newHarness(t, withCaps(tc.caps...), func(o *fakeboard.Options) {
				o.OnQueued = func(fakeboard.RunState) { published.Store(true) }
			})
			c := h.client(wakeClientOpts)
			rtID, caps := h.register(c)
			agentID := h.agent(1)
			w := startWake(t, c, caps)
			w.expect(t, arp.WakeReady)

			reqs := h.wakeRequests()
			if len(reqs) != 1 || isWebSocket(reqs[0]) != tc.wantWS {
				t.Fatalf("wake requests: %d, websocket=%v, want websocket=%v", len(reqs), len(reqs) > 0 && isWebSocket(reqs[0]), tc.wantWS)
			}
			if !tc.wantWS && !strings.Contains(reqs[0].Header.Get("Accept"), "text/event-stream") {
				t.Fatalf("SSE request without Accept: %v", reqs[0].Header)
			}
			if reqs[0].Header.Get("Authorization") != "Bearer "+h.token {
				t.Fatal("wake must be authenticated with the device token")
			}

			runID := h.enqueue(agentID, "s1")
			m := w.expect(t, arp.WakeRunAvailable)
			if !published.Load() {
				t.Fatal("lesson 25: queued must be published before the daemon is woken")
			}
			var data arp.RunAvailableData
			if err := json.Unmarshal(m.Data, &data); err != nil || data.RuntimeID != rtID {
				t.Fatalf("run.available payload %s, want runtime %s", m.Data, rtID)
			}
			if a := h.claim(c, 1, 1)[0]; a.Run.ID != runID {
				t.Fatal("claim after wake returned another run")
			}
			if n := h.fb.WakeConnections(daemonID); n != 1 {
				t.Fatalf("at most one wake connection, got %d", n)
			}
		})
	}
}

// README §9: no wake.* capability means polling only; nothing is opened.
func TestWakeNoTransport(t *testing.T) {
	h := newHarness(t, withCaps(arp.CapV1))
	c := h.client(wakeClientOpts)
	_, caps := h.register(c)
	err := c.RunWake(ctxT(t), client.WakeOptions{ServerCapabilities: caps})
	if !errors.Is(err, client.ErrNoWakeTransport) {
		t.Fatalf("RunWake: %v", err)
	}
	if n := len(h.wakeRequests()); n != 0 {
		t.Fatalf("%d wake requests", n)
	}
}

// §14: GET /daemons/{id}/wake with another daemon's device token → 403
// forbidden, a permanent error for RunWake on both transports.
func TestWakeOtherDaemonTokenForbidden(t *testing.T) {
	for _, caps := range [][]string{{arp.CapV1, arp.CapWakeSSE}, {arp.CapV1, arp.CapWakeWebSocket}} {
		t.Run(caps[1], func(t *testing.T) {
			h := newHarness(t, withCaps(caps...))
			c := h.client(wakeClientOpts)
			h.register(c)
			otherToken := h.fb.AddDevice(otherID)
			intruder := h.client(wakeClientOpts, func(o *client.Options) { o.Token = otherToken })
			err := intruder.RunWake(ctxT(t), client.WakeOptions{ServerCapabilities: caps, MinBackoff: time.Millisecond})
			if client.KindOf(err) != client.KindForbidden || problemCode(err) != arp.CodeForbidden {
				t.Fatalf("RunWake: kind %v code %q (%v)", client.KindOf(err), problemCode(err), err)
			}
			if n := len(h.wakeRequests()); n != 1 {
				t.Fatalf("a 403 must not be retried: %d requests", n)
			}
		})
	}
}

// README §9.1: 404 when the server does not support the requested
// transport; RunWake treats it as permanent and polling continues.
func TestWakeUnsupportedTransport404(t *testing.T) {
	for _, tc := range []struct{ server, announced string }{
		{arp.CapWakeSSE, arp.CapWakeWebSocket},
		{arp.CapWakeWebSocket, arp.CapWakeSSE},
	} {
		t.Run(tc.announced, func(t *testing.T) {
			h := newHarness(t, withCaps(arp.CapV1, tc.server))
			c := h.client(wakeClientOpts)
			h.register(c)
			err := c.RunWake(ctxT(t), client.WakeOptions{ServerCapabilities: []string{tc.announced}, MinBackoff: time.Millisecond})
			if !client.IsNotFound(err) {
				t.Fatalf("RunWake: %v, want 404", err)
			}
			if n := len(h.wakeRequests()); n != 1 {
				t.Fatalf("%d wake requests", n)
			}
		})
	}
}

// §14: ready first, keepalives within wake.keepalive_s keep the connection
// alive (no reconnection), unknown names are ignored.
func TestWakeReadyKeepaliveUnknownNames(t *testing.T) {
	for _, caps := range [][]string{{arp.CapV1, arp.CapWakeSSE}, {arp.CapV1, arp.CapWakeWebSocket}} {
		t.Run(caps[1], func(t *testing.T) {
			h := newHarness(t, withCaps(caps...))
			c := h.client(wakeClientOpts)
			_, sc := h.register(c)
			w := startWake(t, c, sc)
			w.expect(t, arp.WakeReady)

			h.fb.Wake(daemonID, arp.WakeMessage{Event: "run.future_thing", Data: json.RawMessage(`{"x":1}`)})
			h.fb.Wake(daemonID, arp.WakeMessage{Event: arp.WakeDaemonRefresh, Data: json.RawMessage(`{"unknown_field":true}`)})
			w.expect(t, arp.WakeDaemonRefresh)

			// Two periods of the client watchdog (50 ms).
			time.Sleep(100 * time.Millisecond)
			if n := w.readyCount(); n != 1 {
				t.Fatalf("connection was re-opened: %d ready messages", n)
			}
			if n := len(h.wakeRequests()); n != 1 {
				t.Fatalf("%d wake requests", n)
			}
		})
	}
}

// README §9.3: after the connection drops the daemon reconnects (and gets
// a new ready, its cue for the recovery claim). Also across a server
// restart, on both transports.
func TestWakeReconnect(t *testing.T) {
	t.Run("network-drop-sse", func(t *testing.T) {
		h := newHarness(t, withCaps(arp.CapV1, arp.CapWakeSSE))
		c := h.client(wakeClientOpts)
		_, sc := h.register(c)
		agentID := h.agent(1)
		w := startWake(t, c, sc)
		w.expect(t, arp.WakeReady)
		h.hs.CloseClientConnections()
		w.expect(t, arp.WakeReady)
		h.enqueue(agentID, "s1")
		w.expect(t, arp.WakeRunAvailable)
	})
	for _, caps := range [][]string{{arp.CapV1, arp.CapWakeSSE}, {arp.CapV1, arp.CapWakeWebSocket}} {
		t.Run("restart-"+caps[1], func(t *testing.T) {
			h := newHarness(t, withCaps(caps...))
			c := h.client(wakeClientOpts)
			_, sc := h.register(c)
			w := startWake(t, c, sc)
			w.expect(t, arp.WakeReady)

			// A new server process at the same address. Its state is new, so
			// the device is paired again; then the old one goes away.
			old := h.fb
			fb2 := h.newServer(withCaps(caps...))
			c.SetToken(fb2.AddDevice(daemonID))
			h.swap(fb2)
			old.Close()

			w.expect(t, arp.WakeReady)
			h.register(c)
			agentID := h.agent(1)
			h.enqueue(agentID, "s1")
			w.expect(t, arp.WakeRunAvailable)
			if n := fb2.WakeConnections(daemonID); n != 1 {
				t.Fatalf("wake connections on the new server: %d", n)
			}
		})
	}
}
