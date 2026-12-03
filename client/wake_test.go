package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dursofabio/agent-daemon/arp"
)

func TestSelectWakeTransport(t *testing.T) {
	cases := []struct {
		caps []string
		want WakeTransport
	}{
		{[]string{arp.CapV1, arp.CapWakeWebSocket, arp.CapWakeSSE}, WakeSSE},
		{[]string{arp.CapWakeWebSocket}, WakeWebSocket},
		{[]string{arp.CapV1}, WakeNone},
		{nil, WakeNone},
	}
	for _, tc := range cases {
		if got := SelectWakeTransport(tc.caps); got != tc.want {
			t.Errorf("%v: got %q want %q", tc.caps, got, tc.want)
		}
	}
	c := newTestClient(t, "https://arp.example.com", nil)
	if err := c.RunWake(context.Background(), WakeOptions{}); !errors.Is(err, ErrNoWakeTransport) {
		t.Errorf("no transport: %v", err)
	}
}

func TestParseSSE(t *testing.T) {
	stream := "retry: 5000\r\n" +
		": keepalive\r\n" +
		"event: ready\r\ndata: {}\r\n\r\n" +
		"event: run.available\ndata:{\"runtime_id\":\"rt-1\"}\n\n" +
		"event: future.thing\rdata: {\"x\":1}\r\r" +
		"id: 7\nevent: multi\ndata: {\"a\":\ndata: 1}\n\n" +
		"data: no event name\n\n" +
		"event: daemon.refresh\ndata: {}" // EOF without the blank line: not dispatched
	var got []string
	err := parseSSE(strings.NewReader(stream), func(m arp.WakeMessage) {
		got = append(got, m.Event+"="+string(m.Data))
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`ready={}`,
		`run.available={"runtime_id":"rt-1"}`,
		`future.thing={"x":1}`,
		"multi={\"a\":\n1}",
		`message=no event name`,
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestParseSSELineTooLong(t *testing.T) {
	err := parseSSE(strings.NewReader("data: "+strings.Repeat("x", maxWakeMessage+10)+"\n\n"), func(arp.WakeMessage) {})
	if err == nil {
		t.Error("oversize line accepted")
	}
}

// sseServer serves the wake endpoint. Each connection runs handle.
type sseServer struct {
	*recorder
	conns atomic.Int32
}

func newSSEServer(t *testing.T, handle func(n int, w http.ResponseWriter, f http.Flusher, r *http.Request)) *sseServer {
	s := &sseServer{}
	s.recorder = newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != arp.PathWake(testDaemonID) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		n := int(s.conns.Add(1))
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		f := w.(http.Flusher)
		f.Flush()
		handle(n, w, f, r)
	})
	return s
}

func sendSSE(w http.ResponseWriter, f http.Flusher, event, data string) {
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
	f.Flush()
}

// msgLog collects delivered wake messages.
type msgLog struct {
	mu   sync.Mutex
	msgs []string
}

func (l *msgLog) add(m arp.WakeMessage) {
	l.mu.Lock()
	l.msgs = append(l.msgs, m.Event+"="+string(m.Data))
	l.mu.Unlock()
}

func (l *msgLog) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.msgs...)
}

// Lesson 25 (daemon side): a wake message only signals the caller; the
// client never claims on its own, and claims never travel on the channel.
func TestWakeSSEMessagesLesson25(t *testing.T) {
	srv := newSSEServer(t, func(n int, w http.ResponseWriter, f http.Flusher, r *http.Request) {
		sendSSE(w, f, arp.WakeReady, "{}")
		fmt.Fprint(w, ": keepalive\n\n")
		sendSSE(w, f, "unknown.name", `{"x":1}`)
		sendSSE(w, f, arp.WakeRunAvailable, `{"runtime_id":"rt-1","extra":true}`)
		sendSSE(w, f, arp.WakeDaemonRefresh, "")
		<-r.Context().Done()
	})
	c := newTestClient(t, srv.URL, nil)
	var log msgLog
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- c.RunWake(ctx, WakeOptions{ServerCapabilities: []string{arp.CapWakeSSE, arp.CapWakeWebSocket},
			Keepalive: time.Second, OnMessage: log.add})
	}()
	waitFor(t, func() bool { return len(log.get()) == 3 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("RunWake: %v", err)
	}
	want := []string{`ready={}`, `run.available={"runtime_id":"rt-1","extra":true}`, `daemon.refresh={}`}
	if got := log.get(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("messages %q", got)
	}
	reqs := srv.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests: %v", srv.Paths())
	}
	h := reqs[0].Header
	if h.Get("Accept") != "text/event-stream" || h.Get("Authorization") != "Bearer "+testToken ||
		h.Get(arp.HeaderClient) != testClient || h.Get(arp.HeaderCapabilities) == "" {
		t.Errorf("headers %v", h)
	}
}

// A stream that goes silent is closed after 2×keepalive and reopened; a
// stream with keepalive comments stays up.
func TestWakeSSEWatchdog(t *testing.T) {
	const ka = 30 * time.Millisecond
	t.Run("silent", func(t *testing.T) {
		srv := newSSEServer(t, func(n int, w http.ResponseWriter, f http.Flusher, r *http.Request) {
			sendSSE(w, f, arp.WakeReady, "{}")
			<-r.Context().Done() // never another byte
		})
		c := newTestClient(t, srv.URL, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = c.RunWake(ctx, WakeOptions{ServerCapabilities: []string{arp.CapWakeSSE}, Keepalive: ka,
				MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond})
		}()
		waitFor(t, func() bool { return srv.conns.Load() >= 3 })
		cancel()
		<-done
	})
	t.Run("keepalive keeps it open", func(t *testing.T) {
		const ka = 100 * time.Millisecond
		srv := newSSEServer(t, func(n int, w http.ResponseWriter, f http.Flusher, r *http.Request) {
			sendSSE(w, f, arp.WakeReady, "{}")
			tk := time.NewTicker(ka / 3)
			defer tk.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-tk.C:
					fmt.Fprint(w, ": keepalive\n")
					f.Flush()
				}
			}
		})
		c := newTestClient(t, srv.URL, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 4*ka)
		defer cancel()
		_ = c.RunWake(ctx, WakeOptions{ServerCapabilities: []string{arp.CapWakeSSE}, Keepalive: ka,
			MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond})
		if n := srv.conns.Load(); n != 1 {
			t.Errorf("%d connections, want 1", n)
		}
	})
	t.Run("no headers", func(t *testing.T) {
		var conns atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conns.Add(1)
			<-r.Context().Done() // hangs before sending headers
		}))
		defer srv.Close()
		c := newTestClient(t, srv.URL, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = c.RunWake(ctx, WakeOptions{ServerCapabilities: []string{arp.CapWakeSSE}, Keepalive: ka,
				MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond})
		}()
		waitFor(t, func() bool { return conns.Load() >= 2 })
		cancel()
		<-done
	})
}

// README §9.3: backoff 1→30 s with jitter, reset only if the connection
// stayed up ≥10 s after ready.
func TestWakeBackoffReset(t *testing.T) {
	clock := newFakeClock()
	var stable atomic.Bool
	srv := newSSEServer(t, func(n int, w http.ResponseWriter, f http.Flusher, r *http.Request) {
		sendSSE(w, f, arp.WakeReady, "{}")
		// close: the handler returns
	})
	ar := &afterRecorder{}
	c := newTestClient(t, srv.URL, func(o *Options) { o.Now = clock.Now; o.After = ar.After })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ar.onWait = func(time.Duration) {
		switch len(ar.Delays()) {
		case 6:
			stable.Store(true)
		case 8:
			cancel()
		}
	}
	// readyAt is stamped before OnMessage runs, so advancing the clock here
	// makes the connection last exactly 11 s after ready.
	onMsg := func(m arp.WakeMessage) {
		if m.Event == arp.WakeReady && stable.Load() {
			clock.Advance(11 * time.Second)
		}
	}
	err := c.RunWake(ctx, WakeOptions{ServerCapabilities: []string{arp.CapWakeSSE}, Keepalive: time.Second, OnMessage: onMsg})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunWake: %v", err)
	}
	s := time.Second
	want := []time.Duration{1 * s, 2 * s, 4 * s, 8 * s, 16 * s, 30 * s, 1 * s, 1 * s}
	if got := ar.Delays(); !equalDurations(got, want) {
		t.Errorf("delays %v\nwant   %v", got, want)
	}
}

func TestWakePermanentErrors(t *testing.T) {
	codes := map[int]arp.ErrorCode{401: arp.CodeTokenInvalid, 403: arp.CodeForbidden, 404: arp.CodeNotFound}
	for code, ec := range codes {
		srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
			writeProblem(w, code, ec)
		})
		c := newTestClient(t, srv.URL, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := c.RunWake(ctx, WakeOptions{ServerCapabilities: []string{arp.CapWakeSSE}})
		cancel()
		var e *Error
		if !errors.As(err, &e) || e.StatusCode != code || e.Code() != ec || IsRetryable(err) {
			t.Errorf("%d: got %v", code, err)
		}
	}
}

// wsServer accepts WebSocket wake connections.
type wsServer struct {
	*httptest.Server
	conns atomic.Int32
}

func newWSServer(t *testing.T, subprotocols []string, handle func(ctx context.Context, c *websocket.Conn)) *wsServer {
	s := &wsServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testToken || r.Header.Get(arp.HeaderClient) != testClient {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: subprotocols})
		if err != nil {
			return
		}
		defer c.CloseNow()
		s.conns.Add(1)
		handle(r.Context(), c)
	}))
	t.Cleanup(s.Close)
	return s
}

func wsSend(ctx context.Context, c *websocket.Conn, msg string) error {
	return c.Write(ctx, websocket.MessageText, []byte(msg))
}

func TestWakeWebSocketMessagesAndPings(t *testing.T) {
	const ka = 100 * time.Millisecond
	srv := newWSServer(t, []string{arp.WakeSubprotocol}, func(ctx context.Context, c *websocket.Conn) {
		// CloseRead: the daemon must never send data messages; if it did,
		// the connection would be closed with a policy violation.
		ctx = c.CloseRead(ctx)
		_ = wsSend(ctx, c, `{"event":"ready","data":{}}`)
		_ = wsSend(ctx, c, `{"event":"nope","data":{}}`)
		_ = wsSend(ctx, c, `{"event":"run.available","data":{"runtime_id":"rt-9"}}`)
		// Only pings from now on: they must count as liveness.
		tk := time.NewTicker(ka / 3)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				pctx, cancel := context.WithTimeout(ctx, ka)
				err := c.Ping(pctx)
				cancel()
				if err != nil {
					return
				}
			}
		}
	})
	c := newTestClient(t, srv.URL, nil)
	var log msgLog
	ctx, cancel := context.WithTimeout(context.Background(), 4*ka)
	defer cancel()
	err := c.RunWake(ctx, WakeOptions{ServerCapabilities: []string{arp.CapWakeWebSocket}, Keepalive: ka,
		MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond, OnMessage: log.add})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("RunWake: %v", err)
	}
	if n := srv.conns.Load(); n != 1 {
		t.Errorf("%d connections, want 1 (pings must keep it alive)", n)
	}
	want := []string{`ready={}`, `run.available={"runtime_id":"rt-9"}`}
	if got := log.get(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("messages %q", got)
	}
}

func TestWakeWebSocketSilentIsDead(t *testing.T) {
	const ka = 20 * time.Millisecond
	srv := newWSServer(t, []string{arp.WakeSubprotocol}, func(ctx context.Context, c *websocket.Conn) {
		ctx = c.CloseRead(ctx)
		_ = wsSend(ctx, c, `{"event":"ready","data":{}}`)
		<-ctx.Done()
	})
	c := newTestClient(t, srv.URL, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.RunWake(ctx, WakeOptions{ServerCapabilities: []string{arp.CapWakeWebSocket}, Keepalive: ka,
			MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond})
	}()
	waitFor(t, func() bool { return srv.conns.Load() >= 3 })
	cancel()
	<-done
}

// README §9.1: the server must select arp.wake.v1, otherwise the daemon
// closes and backs off.
func TestWakeWebSocketSubprotocolRequired(t *testing.T) {
	var closes sync.Map
	srv := newWSServer(t, nil, func(ctx context.Context, c *websocket.Conn) {
		_, _, err := c.Read(ctx)
		closes.Store(websocket.CloseStatus(err), true)
	})
	ar := &afterRecorder{}
	c := newTestClient(t, srv.URL, func(o *Options) { o.After = ar.After })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ar.onWait = func(time.Duration) {
		if len(ar.Delays()) == 3 {
			cancel()
		}
	}
	err := c.RunWake(ctx, WakeOptions{ServerCapabilities: []string{arp.CapWakeWebSocket}, Keepalive: time.Second})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunWake: %v", err)
	}
	s := time.Second
	if got := ar.Delays(); !equalDurations(got, []time.Duration{s, 2 * s, 4 * s}) {
		t.Errorf("no backoff on subprotocol mismatch: %v", got)
	}
	waitFor(t, func() bool { _, ok := closes.Load(websocket.StatusPolicyViolation); return ok })
}
