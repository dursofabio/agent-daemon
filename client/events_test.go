package client

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dursofabio/agent-daemon/arp"
)

// eventSink records the batches posted to /events.
type eventSink struct {
	*recorder
	mu      sync.Mutex
	batches [][]arp.Event
	sizes   []int
	// respond, if set, decides the answer for batch n (0-based).
	respond func(n int, w http.ResponseWriter) bool
}

func newEventSink(t *testing.T) *eventSink {
	s := &eventSink{}
	s.recorder = newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		n := len(s.sizes) // number of attempts so far
		s.sizes = append(s.sizes, 0)
		respond := s.respond
		s.mu.Unlock()
		if respond != nil && respond(n, w) {
			return
		}
		var req arp.EventsRequest
		reqs := s.Requests()
		body := reqs[len(reqs)-1].Body
		_ = json.Unmarshal(body, &req)
		s.mu.Lock()
		s.batches = append(s.batches, req.Events)
		s.sizes[n] = len(body)
		s.mu.Unlock()
		writeJSON(w, 200, arp.EventsResponse{Accepted: len(req.Events)})
	})
	return s
}

func (s *eventSink) Batches() [][]arp.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]arp.Event(nil), s.batches...)
}

func (s *eventSink) All() []arp.Event {
	var out []arp.Event
	for _, b := range s.Batches() {
		out = append(out, b...)
	}
	return out
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestBatcherSeqAtAndFirstEventImmediate(t *testing.T) {
	sink := newEventSink(t)
	clock := newFakeClock()
	c := newTestClient(t, sink.URL, func(o *Options) { o.Now = clock.Now })
	b := c.NewEventBatcher(EventBatcherOptions{RunID: runA, DispatchToken: "dt", FlushInterval: time.Hour})
	seq, ok := b.Add(arp.Event{Type: arp.EventStatus, Code: "session_started"})
	if !ok || seq != 1 {
		t.Fatalf("seq %d ok %v", seq, ok)
	}
	// The first event leaves without waiting for the (1 h) flush interval.
	waitFor(t, func() bool { return len(sink.All()) == 1 })
	observed := clock.Now()
	clock.Advance(time.Minute) // sending later must not change "at"
	b.Add(arp.Event{Type: arp.EventLog, Level: "info", Message: "a"})
	explicit := arp.NewTime(observed.Add(-time.Second))
	b.Add(arp.Event{Type: arp.EventLog, Level: "info", Message: "b", At: explicit, Seq: 99})
	if err := b.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	all := sink.All()
	if len(all) != 3 {
		t.Fatalf("got %d events", len(all))
	}
	for i, ev := range all {
		if ev.Seq != int64(i+1) {
			t.Errorf("event %d has seq %d", i, ev.Seq)
		}
	}
	if !all[0].At.Equal(observed) || !all[1].At.Equal(observed.Add(time.Minute)) || !all[2].At.Equal(explicit.Time) {
		t.Errorf("at: %v %v %v", all[0].At, all[1].At, all[2].At)
	}
	if req := sink.Requests()[0]; !strings.Contains(string(req.Body), `"dispatch_token":"dt"`) {
		t.Errorf("body %s", req.Body)
	}
	if _, ok := b.Add(arp.Event{Type: arp.EventLog}); ok {
		t.Error("Add after Close accepted")
	}
}

func TestBatcherLimits(t *testing.T) {
	sink := newEventSink(t)
	c := newTestClient(t, sink.URL, nil)
	b := c.NewEventBatcher(EventBatcherOptions{RunID: runA, DispatchToken: "dt", FlushInterval: time.Hour, MaxQueued: 100000})
	// Many small events: at most 500 per batch.
	for i := 0; i < 1203; i++ {
		b.Add(arp.Event{Type: arp.EventLog, Level: "info", Message: "x"})
	}
	// Large events: at most 1 MiB per batch.
	big := strings.Repeat("a", 70<<10) // cut to 64 KiB: 17 of them exceed 1 MiB
	for i := 0; i < 20; i++ {
		b.Add(arp.Event{Type: arp.EventToolEnd, CallID: "c", Status: "ok", Output: big})
	}
	if err := b.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(sink.All()); n != 1223 {
		t.Fatalf("delivered %d events", n)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for i, batch := range sink.batches {
		if len(batch) > arp.MaxEventsPerBatch {
			t.Errorf("batch %d has %d events", i, len(batch))
		}
		if sink.sizes[i] > arp.MaxEventBatchBytes {
			t.Errorf("batch %d is %d bytes", i, sink.sizes[i])
		}
	}
	if b.Dropped() != 0 {
		t.Errorf("dropped %d", b.Dropped())
	}
}

func TestBatcherTruncationAndRedaction(t *testing.T) {
	sink := newEventSink(t)
	c := newTestClient(t, sink.URL, nil)
	b := c.NewEventBatcher(EventBatcherOptions{RunID: runA, DispatchToken: "dt", FlushInterval: time.Hour})
	long := strings.Repeat("€", 30000) // 90000 bytes, 3-byte runes
	b.Add(arp.Event{Type: arp.EventToolStart, CallID: "c1", Tool: "Bash",
		Input: json.RawMessage(`{"command":"sql://u:hunter2@db/x","env":{"API_TOKEN":"abc123"}}`)})
	b.Add(arp.Event{Type: arp.EventToolEnd, CallID: "c1", Status: "ok", Output: "Authorization: Bearer abcdefghijklmnop\n" + long})
	b.Add(arp.Event{Type: arp.EventPermission, Request: json.RawMessage(`{"password":"pw"}`), Decision: "deny"})
	b.Add(arp.Event{Type: arp.EventToolStart, CallID: "c2", Tool: "Write",
		Input: json.RawMessage(`{"content":"` + strings.Repeat("z", 70<<10) + `"}`)})
	b.Add(arp.Event{Type: arp.EventLog, Level: "debug", Message: "raw", Raw: json.RawMessage(`{"x":1}`)})
	b.Add(arp.Event{Type: arp.EventError, Message: "boom", Detail: "DB_PASSWORD=hunter2\n" + long})
	if err := b.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	all := sink.All()
	if len(all) != 6 {
		t.Fatalf("got %d", len(all))
	}
	if d := all[5].Detail; strings.Contains(d, "hunter2") || len(d) > arp.MaxEventFieldBytes || !utf8.ValidString(d) {
		t.Errorf("detail not redacted/truncated: len=%d", len(d))
	}
	in := string(all[0].Input)
	if strings.Contains(in, "hunter2") || strings.Contains(in, "abc123") {
		t.Errorf("input not redacted: %s", in)
	}
	out := all[1].Output
	if strings.Contains(out, "abcdefghijklmnop") {
		t.Error("output not redacted")
	}
	if len(out) > arp.MaxEventFieldBytes || !utf8.ValidString(out) || !all[1].OutputTruncated {
		t.Errorf("truncation: len=%d valid=%v flag=%v", len(out), utf8.ValidString(out), all[1].OutputTruncated)
	}
	if strings.Contains(string(all[2].Request), `"pw"`) {
		t.Errorf("permission request not redacted: %s", all[2].Request)
	}
	if string(all[3].Input) != string(truncatedJSON) {
		t.Errorf("oversize input not replaced: %d bytes", len(all[3].Input))
	}
	if all[4].Raw != nil {
		t.Error("raw sent without events.raw")
	}
}

func TestBatcherMergesTextDeltas(t *testing.T) {
	sink := newEventSink(t)
	c := newTestClient(t, sink.URL, nil)
	b := c.NewEventBatcher(EventBatcherOptions{RunID: runA, DispatchToken: "dt", FlushInterval: time.Hour})
	b.Add(arp.Event{Type: arp.EventStatus, Code: "session_started"})
	waitFor(t, func() bool { return len(sink.All()) == 1 })
	s1, _ := b.Add(arp.Event{Type: arp.EventText, Content: "Hel"})
	s2, _ := b.Add(arp.Event{Type: arp.EventText, Content: "lo"})
	s3, _ := b.Add(arp.Event{Type: arp.EventThinking, Content: "hm"})
	s4, _ := b.Add(arp.Event{Type: arp.EventText, Content: "!"})
	if s1 != 2 || s2 != 2 || s3 != 3 || s4 != 4 {
		t.Errorf("seqs %d %d %d %d", s1, s2, s3, s4)
	}
	_ = b.Close(context.Background())
	all := sink.All()
	if len(all) != 4 || all[1].Content != "Hello" {
		t.Errorf("events %+v", all)
	}
}

// A secret split across two text deltas is still redacted, because
// redaction runs after merging.
func TestBatcherRedactsAcrossDeltas(t *testing.T) {
	sink := newEventSink(t)
	c := newTestClient(t, sink.URL, nil)
	b := c.NewEventBatcher(EventBatcherOptions{RunID: runA, DispatchToken: "dt", FlushInterval: time.Hour})
	b.Add(arp.Event{Type: arp.EventStatus, Code: "x"})
	waitFor(t, func() bool { return len(sink.All()) == 1 })
	b.Add(arp.Event{Type: arp.EventText, Content: "key dvt_abcd"})
	b.Add(arp.Event{Type: arp.EventText, Content: "efgh12345678 end"})
	_ = b.Close(context.Background())
	if c := sink.All()[1].Content; strings.Contains(c, "efgh") {
		t.Errorf("leak: %q", c)
	}
}

func TestBatcherStaleStopsSilently(t *testing.T) {
	sink := newEventSink(t)
	sink.respond = func(n int, w http.ResponseWriter) bool {
		writeProblem(w, http.StatusConflict, arp.CodeStaleDispatch)
		return true
	}
	c := newTestClient(t, sink.URL, nil)
	var stops atomic.Int32
	var stopErr atomic.Value
	b := c.NewEventBatcher(EventBatcherOptions{RunID: runA, DispatchToken: "old", FlushInterval: 5 * time.Millisecond,
		OnStop: func(err error) { stops.Add(1); stopErr.Store(err) }})
	b.Add(arp.Event{Type: arp.EventLog, Message: "a"})
	waitFor(t, func() bool { return stops.Load() == 1 })
	if !IsStaleDispatch(stopErr.Load().(error)) {
		t.Errorf("stop err %v", stopErr.Load())
	}
	if _, ok := b.Add(arp.Event{Type: arp.EventLog}); ok {
		t.Error("Add accepted after stale")
	}
	_ = b.Close(context.Background())
	if n := len(sink.Requests()); n != 1 {
		t.Errorf("%d requests after stale", n)
	}
	if stops.Load() != 1 {
		t.Errorf("OnStop called %d times", stops.Load())
	}
}

// Failed batches are retried a few times, then dropped: seq keeps
// increasing and the server tolerates the gap.
func TestBatcherTransientRetryThenGap(t *testing.T) {
	sink := newEventSink(t)
	sink.respond = func(n int, w http.ResponseWriter) bool {
		if n < 3 { // first batch fails MaxAttempts (3) times
			writeProblem(w, http.StatusServiceUnavailable, "")
			return true
		}
		return false
	}
	c := newTestClient(t, sink.URL, nil)
	b := c.NewEventBatcher(EventBatcherOptions{RunID: runA, DispatchToken: "dt", FlushInterval: 5 * time.Millisecond})
	b.Add(arp.Event{Type: arp.EventLog, Message: "lost"})
	waitFor(t, func() bool { return b.Dropped() == 1 })
	b.Add(arp.Event{Type: arp.EventLog, Message: "kept"})
	_ = b.Close(context.Background())
	all := sink.All()
	if len(all) != 1 || all[0].Seq != 2 || all[0].Message != "kept" {
		t.Errorf("events %+v", all)
	}
}

func TestBatcherTransientRetrySucceeds(t *testing.T) {
	sink := newEventSink(t)
	sink.respond = func(n int, w http.ResponseWriter) bool {
		if n == 0 {
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		return false
	}
	c := newTestClient(t, sink.URL, nil)
	b := c.NewEventBatcher(EventBatcherOptions{RunID: runA, DispatchToken: "dt", FlushInterval: 5 * time.Millisecond})
	b.Add(arp.Event{Type: arp.EventLog, Message: "a"})
	waitFor(t, func() bool { return len(sink.All()) == 1 })
	_ = b.Close(context.Background())
	if all := sink.All(); all[0].Seq != 1 || b.Dropped() != 0 {
		t.Errorf("events %+v dropped %d", all, b.Dropped())
	}
}

func TestBatcherQueueOverflowDropsOldest(t *testing.T) {
	sink := newEventSink(t)
	c := newTestClient(t, sink.URL, nil)
	b := c.NewEventBatcher(EventBatcherOptions{RunID: runA, DispatchToken: "dt", FlushInterval: time.Hour, MaxQueued: 3})
	b.Add(arp.Event{Type: arp.EventLog, Message: "0"})
	waitFor(t, func() bool { return len(sink.All()) == 1 })
	for i := 0; i < 5; i++ {
		b.Add(arp.Event{Type: arp.EventLog, Message: "x"})
	}
	_ = b.Close(context.Background())
	all := sink.All()
	if len(all) != 4 || all[1].Seq != 4 || b.Dropped() != 2 {
		t.Errorf("events %d first-seq %d dropped %d", len(all), all[1].Seq, b.Dropped())
	}
}

func TestSnapshotSender(t *testing.T) {
	var mu sync.Mutex
	var usageBodies []arp.UsageRequest
	var sessions []string
	failUsage := atomic.Bool{}
	failUsage.Store(true)
	var srv *recorder
	lastBody := func() []byte { reqs := srv.Requests(); return reqs[len(reqs)-1].Body }
	srv = newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/session"):
			var req arp.SessionRequest
			_ = json.Unmarshal(lastBody(), &req)
			mu.Lock()
			sessions = append(sessions, req.SessionID)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/usage"):
			if failUsage.Swap(false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			var req arp.UsageRequest
			_ = json.Unmarshal(lastBody(), &req)
			mu.Lock()
			usageBodies = append(usageBodies, req)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		}
	})
	c := newTestClient(t, srv.URL, nil)
	s := c.NewSnapshotSender(SnapshotSenderOptions{RunID: runA, DispatchToken: "dt", Interval: 5 * time.Millisecond})
	s.SetSession("sess-1")
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(sessions) == 1 })
	s.SetUsage(arp.Usage{Provider: "claude", Model: "m1", Input: 10, Output: 1})
	s.SetUsage(arp.Usage{Provider: "claude", Model: "m1", Input: 20, Output: 2}) // overwrites
	s.SetUsage(arp.Usage{Provider: "claude", Model: "m0", Input: 5})
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(usageBodies) >= 1 })
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	last := usageBodies[len(usageBodies)-1]
	if len(last.Usage) != 2 || last.Usage[0].Model != "m0" || last.Usage[1].Input != 20 || last.DispatchToken != "dt" {
		t.Errorf("usage %+v", last)
	}
	if len(sessions) != 1 || sessions[0] != "sess-1" {
		t.Errorf("sessions %v", sessions)
	}
}

// The supervisor's natural reaction to OnStop is to close the batcher; that
// must not deadlock. Close also honors its context while a POST hangs.
func TestBatcherCloseFromOnStopAndCloseDeadline(t *testing.T) {
	sink := newEventSink(t)
	sink.respond = func(n int, w http.ResponseWriter) bool {
		writeProblem(w, http.StatusNotFound, arp.CodeNotFound)
		return true
	}
	c := newTestClient(t, sink.URL, nil)
	closed := make(chan error, 1)
	var b *EventBatcher
	b = c.NewEventBatcher(EventBatcherOptions{RunID: runA, DispatchToken: "dt", FlushInterval: time.Hour,
		OnStop: func(error) { closed <- b.Close(context.Background()) }})
	b.Add(arp.Event{Type: arp.EventLog, Message: "x"})
	select {
	case err := <-closed:
		if !IsNotFound(err) {
			t.Errorf("Close: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close from OnStop deadlocked")
	}

	hang := make(chan struct{})
	defer close(hang)
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) { <-hang })
	c2 := newTestClient(t, srv.URL, nil)
	b2 := c2.NewEventBatcher(EventBatcherOptions{RunID: runA, DispatchToken: "dt", FlushInterval: time.Hour})
	b2.Add(arp.Event{Type: arp.EventLog, Message: "x"})
	waitFor(t, func() bool { return len(srv.Requests()) == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_ = b2.Close(ctx)
	if d := time.Since(start); d > time.Second {
		t.Errorf("Close took %v despite its deadline", d)
	}
}

func TestSnapshotSenderCloseFromOnStop(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, http.StatusConflict, arp.CodeStaleDispatch)
	})
	c := newTestClient(t, srv.URL, nil)
	closed := make(chan error, 1)
	var s *SnapshotSender
	s = c.NewSnapshotSender(SnapshotSenderOptions{RunID: runA, DispatchToken: "dt", Interval: time.Hour,
		OnStop: func(error) { closed <- s.Close(context.Background()) }})
	s.SetSession("x")
	select {
	case err := <-closed:
		if !IsStaleDispatch(err) {
			t.Errorf("Close: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close from OnStop deadlocked")
	}
}
