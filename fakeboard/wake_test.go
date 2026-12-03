package fakeboard_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/fakeboard"
)

type sseStream struct {
	resp *http.Response
	sc   *bufio.Scanner
}

func (e *env) openSSE(ctx context.Context, daemonID, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", e.hs.URL+arp.PathWake(daemonID), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(arp.HeaderClient, testClient)
	req.Header.Set(arp.HeaderCapabilities, testCaps)
	return http.DefaultClient.Do(req)
}

// next returns the next SSE record: either a comment line or an
// event/data pair.
func (s *sseStream) next(t *testing.T) (event, data, comment string) {
	t.Helper()
	for s.sc.Scan() {
		line := s.sc.Text()
		switch {
		case line == "":
			if event != "" || data != "" {
				return event, data, ""
			}
		case strings.HasPrefix(line, ":"):
			return "", "", strings.TrimSpace(line[1:])
		case strings.HasPrefix(line, "event: "):
			event = line[len("event: "):]
		case strings.HasPrefix(line, "data: "):
			data = line[len("data: "):]
		}
	}
	t.Fatalf("stream ended: %v", s.sc.Err())
	return
}

// nextEvent skips keepalives.
func (s *sseStream) nextEvent(t *testing.T) (string, string) {
	t.Helper()
	for {
		ev, data, comment := s.next(t)
		if comment == "" {
			return ev, data
		}
	}
}

// §14: wake, ready first, keepalive within wake.keepalive_s, unknown names
// passed through untouched (the daemon ignores them). Lesson 25: queued is
// published (OnQueued) before the daemon is woken.
func TestWakeSSE(t *testing.T) {
	var queuedBeforeWake atomic.Int32
	e, agentID, rtID := setup(t, func(o *fakeboard.Options) {
		o.OnQueued = func(fakeboard.RunState) { queuedBeforeWake.Add(1) }
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := e.openSSE(ctx, e.daemonID, e.token)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("cache control %q", cc)
	}
	s := &sseStream{resp: resp, sc: bufio.NewScanner(resp.Body)}
	ev, data, comment := s.next(t)
	if ev != arp.WakeReady || data != "{}" || comment != "" {
		t.Fatalf("first message: %q %q %q", ev, data, comment)
	}
	// Keepalive comment (20 ms in tests).
	for {
		_, _, c := s.next(t)
		if c == "keepalive" {
			break
		}
	}

	e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	ev, data = s.nextEvent(t)
	if ev != arp.WakeRunAvailable {
		t.Fatalf("event %q", ev)
	}
	var rad arp.RunAvailableData
	if err := json.Unmarshal([]byte(data), &rad); err != nil || rad.RuntimeID != rtID {
		t.Fatalf("data %q: %v", data, err)
	}
	if queuedBeforeWake.Load() != 1 {
		t.Fatal("OnQueued not called before the wake")
	}

	e.srv.Wake(e.daemonID, arp.WakeMessage{Event: "future.thing", Data: json.RawMessage("{\n  \"a\": 1\n}")})
	ev, data = s.nextEvent(t)
	if ev != "future.thing" || data != `{"a":1}` {
		t.Fatalf("unknown event: %q %q", ev, data)
	}
	e.srv.Wake(e.daemonID, arp.WakeMessage{Event: arp.WakeDaemonRefresh})
	if ev, data = s.nextEvent(t); ev != arp.WakeDaemonRefresh || data != "{}" {
		t.Fatalf("refresh: %q %q", ev, data)
	}
	if n := e.srv.WakeConnections(e.daemonID); n != 1 {
		t.Fatalf("connections: %d", n)
	}
}

// §14: GET /daemons/{id}/wake with another daemon's device token → 403.
func TestConformanceWakeOtherDaemonForbidden(t *testing.T) {
	e := newEnv(t)
	other := e.srv.AddDevice("0193a000-0000-7000-8000-000000000002")
	e.fails(403, arp.CodeForbidden, "GET", arp.PathWake(e.daemonID), other, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, e.hs.URL+arp.PathWake(e.daemonID), &websocket.DialOptions{
		Subprotocols: []string{arp.WakeSubprotocol},
		HTTPHeader:   wsHeader(other),
	})
	if err == nil {
		t.Fatal("dial succeeded")
	}
	if resp != nil {
		defer resp.Body.Close()
	}
	if resp == nil || resp.StatusCode != 403 {
		t.Fatalf("ws: %v", err)
	}
}

func TestWakeTransportNotAnnounced(t *testing.T) {
	e := newEnv(t, func(o *fakeboard.Options) { o.Capabilities = []string{arp.CapV1, arp.CapWakeWebSocket} })
	e.fails(404, arp.CodeNotFound, "GET", arp.PathWake(e.daemonID), e.token, nil) // no Accept: neither transport
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := e.openSSE(ctx, e.daemonID, e.token)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("sse without wake.sse: %d", resp.StatusCode)
	}

	e2 := newEnv(t, func(o *fakeboard.Options) { o.Capabilities = []string{arp.CapV1, arp.CapWakeSSE} })
	_, wsResp, err := websocket.Dial(ctx, e2.hs.URL+arp.PathWake(e2.daemonID), &websocket.DialOptions{
		Subprotocols: []string{arp.WakeSubprotocol},
		HTTPHeader:   wsHeader(e2.token),
	})
	if wsResp != nil {
		defer wsResp.Body.Close()
	}
	if err == nil || wsResp == nil || wsResp.StatusCode != 404 {
		t.Fatalf("ws without wake.websocket: %v", err)
	}
}

func wsHeader(token string) http.Header {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	h.Set(arp.HeaderClient, testClient)
	h.Set(arp.HeaderCapabilities, testCaps)
	return h
}

func TestWakeWebSocket(t *testing.T) {
	e, agentID, rtID := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pings := make(chan struct{}, 16)
	c, resp, err := websocket.Dial(ctx, e.hs.URL+arp.PathWake(e.daemonID), &websocket.DialOptions{
		Subprotocols: []string{arp.WakeSubprotocol},
		HTTPHeader:   wsHeader(e.token),
		OnPingReceived: func(context.Context, []byte) bool {
			select {
			case pings <- struct{}{}:
			default:
			}
			return true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Body != nil {
		resp.Body.Close()
	}
	defer func() { _ = c.CloseNow() }()
	if c.Subprotocol() != arp.WakeSubprotocol {
		t.Fatalf("subprotocol %q", c.Subprotocol())
	}

	msgs := make(chan arp.WakeMessage, 16)
	go func() {
		for {
			typ, b, err := c.Read(ctx)
			if err != nil {
				close(msgs)
				return
			}
			if typ != websocket.MessageText {
				t.Errorf("frame type %v", typ)
			}
			var m arp.WakeMessage
			if err := json.Unmarshal(b, &m); err != nil {
				t.Errorf("frame %s: %v", b, err)
			}
			msgs <- m
		}
	}()
	recv := func() arp.WakeMessage {
		select {
		case m, ok := <-msgs:
			if !ok {
				t.Fatal("connection closed")
			}
			return m
		case <-ctx.Done():
			t.Fatal("timeout")
		}
		return arp.WakeMessage{}
	}
	if m := recv(); m.Event != arp.WakeReady || string(m.Data) != "{}" {
		t.Fatalf("first: %+v", m)
	}
	select {
	case <-pings:
	case <-ctx.Done():
		t.Fatal("no ping")
	}
	// Client data messages are ignored, not fatal.
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"event":"hello"}`)); err != nil {
		t.Fatal(err)
	}
	e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s1")})
	m := recv()
	var rad arp.RunAvailableData
	if m.Event != arp.WakeRunAvailable || json.Unmarshal(m.Data, &rad) != nil || rad.RuntimeID != rtID {
		t.Fatalf("run.available: %+v", m)
	}
	// Still alive after the ignored message and more pings.
	<-pings
	e.srv.Wake(e.daemonID, arp.WakeMessage{Event: arp.WakeDaemonRefresh})
	if m := recv(); m.Event != arp.WakeDaemonRefresh {
		t.Fatalf("refresh: %+v", m)
	}
}

func TestWakeWebSocketRequiresSubprotocol(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, e.hs.URL+arp.PathWake(e.daemonID), &websocket.DialOptions{
		HTTPHeader: wsHeader(e.token),
	})
	if resp != nil {
		defer resp.Body.Close()
	}
	if err == nil || resp == nil || resp.StatusCode != 400 {
		t.Fatalf("dial without subprotocol: %v", err)
	}
}

func TestWakeServerCloseEndsStreams(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := e.openSSE(ctx, e.daemonID, e.token)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	s := &sseStream{resp: resp, sc: bufio.NewScanner(resp.Body)}
	if ev, _ := s.nextEvent(t); ev != arp.WakeReady {
		t.Fatal("no ready")
	}
	e.srv.Close()
	for s.sc.Scan() {
	}
	if n := e.srv.WakeConnections(e.daemonID); n != 0 {
		t.Fatalf("connections after close: %d", n)
	}
}

// README §9.3: a terminal transition that unblocks queued work for the
// daemon (here the agent concurrency of 1) sends run.available; one that
// unblocks nothing does not.
func TestWakeAfterTerminalTransitionUnblocks(t *testing.T) {
	e, agentID, rtID := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := e.openSSE(ctx, e.daemonID, e.token)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	s := &sseStream{resp: resp, sc: bufio.NewScanner(resp.Body)}
	if ev, _ := s.nextEvent(t); ev != arp.WakeReady {
		t.Fatalf("first event %q", ev)
	}
	sentinel := func() {
		t.Helper()
		e.srv.Wake(e.daemonID, arp.WakeMessage{Event: "test.sentinel"})
		if ev, data := s.nextEvent(t); ev != "test.sentinel" {
			t.Fatalf("unexpected wake before the sentinel: %q %q", ev, data)
		}
	}
	expectRunAvailable := func() {
		t.Helper()
		ev, data := s.nextEvent(t)
		var rad arp.RunAvailableData
		if ev != arp.WakeRunAvailable || json.Unmarshal([]byte(data), &rad) != nil || rad.RuntimeID != rtID {
			t.Fatalf("want run.available for %s, got %q %q", rtID, ev, data)
		}
	}

	a := running(e, agentID, rtID, "s1")
	expectRunAvailable() // enqueue of s1
	e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject("s2")})
	expectRunAvailable() // enqueue of s2, blocked by the agent concurrency
	if len(e.claim(1)) != 0 {
		t.Fatal("s2 claimable while s1 runs")
	}
	e.must(200, "POST", arp.PathComplete(a.Run.ID), e.token, arp.CompleteRequest{DispatchToken: a.Run.DispatchToken}, nil)
	expectRunAvailable() // s1 terminal unblocks s2
	sentinel()

	b := e.claim(1)
	if len(b) != 1 {
		t.Fatal("s2 not claimable after s1 ended")
	}
	e.start(b[0], rtID)
	e.must(200, "POST", arp.PathComplete(b[0].Run.ID), e.token, arp.CompleteRequest{DispatchToken: b[0].Run.DispatchToken}, nil)
	sentinel() // nothing queued: no wake
}
