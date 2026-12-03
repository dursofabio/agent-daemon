package client

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
)

const (
	testToken    = "dvt_testtoken0123456789"
	testDaemonID = "01934f6e-0000-7000-8000-000000000001"
	testClient   = "agentd/test (testos; testarch)"
)

// fakeClock is a manually advanced clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)}
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}

// afterRecorder replaces time.After: it records the requested delays and
// fires immediately, so backoff tests never sleep.
type afterRecorder struct {
	mu     sync.Mutex
	delays []time.Duration
	// onWait, if set, runs on every wait (e.g. to advance a fake clock).
	onWait func(time.Duration)
}

func (a *afterRecorder) After(d time.Duration) <-chan time.Time {
	a.mu.Lock()
	a.delays = append(a.delays, d)
	a.mu.Unlock()
	if a.onWait != nil {
		a.onWait(d)
	}
	ch := make(chan time.Time, 1)
	ch <- time.Time{}
	return ch
}

func (a *afterRecorder) Delays() []time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]time.Duration(nil), a.delays...)
}

// noJitter makes the jitter factor exactly 1.
func noJitter() float64 { return 0.5 }

type recorded struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

// recorder is an httptest server that records every request and answers
// through a per-test handler.
type recorder struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []recorded
}

func newRecorder(t *testing.T, h http.HandlerFunc) *recorder {
	t.Helper()
	r := &recorder{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.reqs = append(r.reqs, recorded{Method: req.Method, Path: req.URL.EscapedPath(), Header: req.Header.Clone(), Body: b})
		r.mu.Unlock()
		h(w, req)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *recorder) Requests() []recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recorded(nil), r.reqs...)
}

func (r *recorder) Paths() []string {
	var out []string
	for _, q := range r.Requests() {
		out = append(out, q.Method+" "+q.Path)
	}
	return out
}

func newTestClient(t *testing.T, baseURL string, mod func(*Options)) *Client {
	t.Helper()
	o := Options{
		BaseURL:      baseURL,
		Token:        testToken,
		DaemonID:     testDaemonID,
		ClientName:   testClient,
		Capabilities: []string{arp.CapV1, arp.CapWorkspaceLocalWorktree},
		Rand:         noJitter,
	}
	if mod != nil {
		mod(&o)
	}
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeProblem(w http.ResponseWriter, status int, code arp.ErrorCode) {
	w.Header().Set("Content-Type", arp.ProblemContentType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(arp.Problem{Type: "about:blank", Title: string(code), Status: status, Code: code})
}
