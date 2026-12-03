package client

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
)

// README §6.4: the status poll decides between continuing, cancelling (with
// cancel-ack) and stopping at once (terminal status or 404 not_found,
// without cancel-ack). Errors that are not an ARP answer never stop.
func TestPollActionOf(t *testing.T) {
	notFound := &Error{StatusCode: 404, Problem: &arp.Problem{Status: 404, Code: arp.CodeNotFound}}
	bare404 := &Error{StatusCode: 404, Body: "<h1>Not Found</h1>"}
	unauth := &Error{StatusCode: 401, Problem: &arp.Problem{Status: 401, Code: arp.CodeTokenInvalid}}
	cases := []struct {
		name string
		st   arp.StatusResponse
		err  error
		want PollAction
	}{
		{"running", arp.StatusResponse{Status: arp.StatusRunning}, nil, PollContinue},
		{"cancel requested", arp.StatusResponse{Status: arp.StatusRunning, CancelRequested: true}, nil, PollCancel},
		{"completed", arp.StatusResponse{Status: arp.StatusCompleted}, nil, PollStop},
		{"failed", arp.StatusResponse{Status: arp.StatusFailed}, nil, PollStop},
		{"cancelled", arp.StatusResponse{Status: arp.StatusCancelled}, nil, PollStop},
		{"terminal wins over cancel_requested", arp.StatusResponse{Status: arp.StatusCancelled, CancelRequested: true}, nil, PollStop},
		{"404 not_found", arp.StatusResponse{}, notFound, PollStop},
		{"bare 404", arp.StatusResponse{}, bare404, PollContinue},
		{"network", arp.StatusResponse{}, &Error{Err: errors.New("connection reset")}, PollContinue},
		{"503", arp.StatusResponse{}, &Error{StatusCode: 503}, PollContinue},
		{"device token 401", arp.StatusResponse{}, unauth, PollContinue},
	}
	for _, tc := range cases {
		if got := PollActionOf(tc.st, tc.err); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A bare 404 on /events (a proxy, a deploy window) must not stop the
// batcher: the batch is retried and OnStop is never called.
func TestBatcherBare404IsTransient(t *testing.T) {
	sink := newEventSink(t)
	sink.respond = func(n int, w http.ResponseWriter) bool {
		if n < 2 {
			bare404(w)
			return true
		}
		return false
	}
	c := newTestClient(t, sink.URL, nil)
	var stops atomic.Int32
	b := c.NewEventBatcher(EventBatcherOptions{RunID: runA, DispatchToken: "dt", FlushInterval: 5 * time.Millisecond,
		OnStop: func(error) { stops.Add(1) }})
	b.Add(arp.Event{Type: arp.EventLog, Message: "a"})
	waitFor(t, func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		return len(sink.batches) == 1
	})
	if err := b.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if stops.Load() != 0 || b.Dropped() != 0 {
		t.Errorf("stops %d dropped %d", stops.Load(), b.Dropped())
	}
}

// The same holds for the snapshot sender.
func TestSnapshotSenderBare404IsTransient(t *testing.T) {
	var n atomic.Int32
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			bare404(w)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	c := newTestClient(t, srv.URL, nil)
	var stops atomic.Int32
	s := c.NewSnapshotSender(SnapshotSenderOptions{RunID: runA, DispatchToken: "dt", Interval: 5 * time.Millisecond,
		OnStop: func(error) { stops.Add(1) }})
	s.SetSession("sess-1")
	waitFor(t, func() bool { return n.Load() >= 2 })
	if err := s.Close(context.Background()); err != nil || stops.Load() != 0 {
		t.Fatalf("Close %v, stops %d", err, stops.Load())
	}
}

// idleTransport fails every request at the network level and counts the
// calls to CloseIdleConnections.
type idleTransport struct {
	mu     sync.Mutex
	fail   bool
	closes int
}

func (f *idleTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	fail := f.fail
	f.mu.Unlock()
	if fail {
		return nil, errors.New("dial tcp: connection refused")
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
		Body: http.NoBody, Request: r}, nil
}

func (f *idleTransport) CloseIdleConnections() {
	f.mu.Lock()
	f.closes++
	f.mu.Unlock()
}

func (f *idleTransport) set(fail bool) {
	f.mu.Lock()
	f.fail = fail
	f.mu.Unlock()
}

func (f *idleTransport) Closes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closes
}

// After 2 consecutive network failures of the heartbeat the idle keep-alive
// connections are closed, so a dead pooled socket (laptop sleep, network
// change) does not delay recovery.
func TestHeartbeatClosesIdleConnections(t *testing.T) {
	tr := &idleTransport{fail: true}
	c := newTestClient(t, "https://arp.example.test", func(o *Options) { o.HTTPClient = &http.Client{Transport: tr} })
	hb := func() error { _, err := c.Heartbeat(context.Background(), arp.HeartbeatRequest{}); return err }

	if err := hb(); !IsRetryable(err) || tr.Closes() != 0 {
		t.Fatalf("first failure: %v, closes %d", err, tr.Closes())
	}
	_ = hb()
	if tr.Closes() != 1 {
		t.Fatalf("after 2 failures: closes %d", tr.Closes())
	}
	_ = hb()
	if tr.Closes() != 1 {
		t.Fatalf("after 3 failures: closes %d", tr.Closes())
	}
	_ = hb()
	if tr.Closes() != 2 {
		t.Fatalf("after 4 failures: closes %d", tr.Closes())
	}
	// A success resets the count.
	tr.set(false)
	if err := hb(); err != nil {
		t.Fatal(err)
	}
	tr.set(true)
	_ = hb()
	if tr.Closes() != 2 {
		t.Fatalf("one failure after a success: closes %d", tr.Closes())
	}
	// The caller's cancellation is not a network failure.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = c.Heartbeat(ctx, arp.HeartbeatRequest{})
	if tr.Closes() != 2 {
		t.Fatalf("cancellation counted: closes %d", tr.Closes())
	}
	_ = hb()
	if tr.Closes() != 3 {
		t.Fatalf("second consecutive network failure: closes %d", tr.Closes())
	}
}

// hangTransport blocks every request until its context ends, like a dead
// pooled socket after a sleep, and counts CloseIdleConnections.
type hangTransport struct{ closes atomic.Int32 }

func (h *hangTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func (h *hangTransport) CloseIdleConnections() { h.closes.Add(1) }

// A heartbeat cut by the caller's deadline counts as a network failure.
func TestHeartbeatDeadlineCountsAsNetworkFailure(t *testing.T) {
	tr := &hangTransport{}
	c := newTestClient(t, "https://arp.example.test", func(o *Options) { o.HTTPClient = &http.Client{Transport: tr} })
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, _ = c.Heartbeat(ctx, arp.HeartbeatRequest{})
		cancel()
	}
	if n := tr.closes.Load(); n != 1 {
		t.Fatalf("closes %d, want 1", n)
	}
}

// An HTTP error response is not a network failure: it resets the count.
func TestHeartbeatHTTPErrorsDoNotCloseIdle(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) { writeProblem(w, 503, "") })
	var closes atomic.Int32
	base := http.DefaultTransport.(*http.Transport).Clone()
	c := newTestClient(t, srv.URL, func(o *Options) {
		o.HTTPClient = &http.Client{Transport: closeCounter{base, &closes}}
	})
	for i := 0; i < 4; i++ {
		_, _ = c.Heartbeat(context.Background(), arp.HeartbeatRequest{})
	}
	if closes.Load() != 0 {
		t.Errorf("closes %d", closes.Load())
	}
}

type closeCounter struct {
	*http.Transport
	n *atomic.Int32
}

func (c closeCounter) CloseIdleConnections() { c.n.Add(1); c.Transport.CloseIdleConnections() }

// A wake endpoint answering a bare 404 is retried with backoff, not treated
// as "transport unsupported".
func TestWakeBare404Reconnects(t *testing.T) {
	var n atomic.Int32
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		bare404(w)
	})
	ar := &afterRecorder{}
	c := newTestClient(t, srv.URL, func(o *Options) { o.After = ar.After })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.RunWake(ctx, WakeOptions{ServerCapabilities: []string{arp.CapWakeSSE}}) }()
	waitFor(t, func() bool { return n.Load() >= 3 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("RunWake: %v", err)
	}
}
