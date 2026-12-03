package conformance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/client"
	"github.com/dursofabio/agent-daemon/fakeboard"
)

const (
	daemonID = "0193a000-0000-7000-8000-0000000000d1"
	otherID  = "0193a000-0000-7000-8000-0000000000d2"
)

// clock is the fake clock shared by the client and the fake server, so that
// event times, leases, grace periods and the quarantine span are all
// measured on the same timeline.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// recorded is one request seen by the server, in arrival order.
type recorded struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

// logSink keeps the Warn and Error records emitted by the client, to prove
// that some paths are silent (README §1.3: stale work is discarded without
// noise).
type logSink struct {
	mu   sync.Mutex
	msgs []string
}

func (l *logSink) Enabled(context.Context, slog.Level) bool { return true }
func (l *logSink) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		l.mu.Lock()
		l.msgs = append(l.msgs, r.Level.String()+" "+r.Message)
		l.mu.Unlock()
	}
	return nil
}
func (l *logSink) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *logSink) WithGroup(string) slog.Handler      { return l }
func (l *logSink) Noisy() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.msgs...)
}

// harness is one fake server behind a recording, swappable handler.
type harness struct {
	t     *testing.T
	clk   *clock
	fb    *fakeboard.Server
	token string
	hs    *httptest.Server
	logs  *logSink

	handler atomic.Pointer[http.Handler]

	mu    sync.Mutex
	reqs  []recorded
	drops map[string]int // "METHOD path" → responses to lose
}

func newHarness(t *testing.T, mods ...func(*fakeboard.Options)) *harness {
	t.Helper()
	h := &harness{
		t:     t,
		clk:   &clock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)},
		logs:  &logSink{},
		drops: map[string]int{},
	}
	h.hs = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.hs.Close)
	h.swap(h.newServer(mods...))
	h.token = h.fb.AddDevice(daemonID)
	return h
}

// newServer builds a fakeboard on the shared clock. Its wake streams are
// ended at cleanup, before the HTTP server waits for open connections.
func (h *harness) newServer(mods ...func(*fakeboard.Options)) *fakeboard.Server {
	opts := fakeboard.Options{Now: h.clk.Now, WakeKeepalive: 10 * time.Millisecond}
	for _, m := range mods {
		m(&opts)
	}
	fb := fakeboard.New(opts)
	h.t.Cleanup(fb.Close)
	return fb
}

// swap points the HTTP server at fb (a server "restart").
func (h *harness) swap(fb *fakeboard.Server) {
	h.fb = fb
	hd := fb.Handler()
	h.handler.Store(&hd)
}

func (h *harness) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	key := r.Method + " " + r.URL.EscapedPath()
	h.mu.Lock()
	h.reqs = append(h.reqs, recorded{Method: r.Method, Path: r.URL.EscapedPath(), Header: r.Header.Clone(), Body: body})
	drop := h.drops[key] > 0
	if drop {
		h.drops[key]--
	}
	h.mu.Unlock()
	next := *h.handler.Load()
	if drop {
		// The server processes the request, then the response is lost on
		// the way back (connection aborted).
		next.ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	}
	next.ServeHTTP(w, r)
}

// loseResponses makes the next n responses to method+path vanish after the
// server has processed the request.
func (h *harness) loseResponses(method, path string, n int) {
	h.mu.Lock()
	h.drops[method+" "+path] = n
	h.mu.Unlock()
}

func (h *harness) requests() []recorded {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]recorded(nil), h.reqs...)
}

// calls returns "METHOD path" of every recorded request, in order.
func (h *harness) calls() []string {
	var out []string
	for _, r := range h.requests() {
		out = append(out, r.Method+" "+r.Path)
	}
	return out
}

func (h *harness) count(method, path string) int {
	n := 0
	for _, c := range h.calls() {
		if c == method+" "+path {
			n++
		}
	}
	return n
}

// immediate replaces time.After so that outbox backoffs never sleep. It
// records the requested delays.
type immediate struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (a *immediate) After(d time.Duration) <-chan time.Time {
	a.mu.Lock()
	a.delays = append(a.delays, d)
	a.mu.Unlock()
	ch := make(chan time.Time, 1)
	ch <- time.Time{}
	return ch
}

func (a *immediate) Delays() []time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]time.Duration(nil), a.delays...)
}

// outboxAttempts is the number of calls Deliver makes for one report in
// these tests (README §11 uses 6: first try + 4/8/16/32/64 s).
const outboxAttempts = 3

// client returns a daemon-side client on the shared clock. Waits are
// immediate (see immediate) unless a mod sets After.
func (h *harness) client(mods ...func(*client.Options)) *client.Client {
	h.t.Helper()
	o := client.Options{
		BaseURL:      h.hs.URL,
		Token:        h.token,
		DaemonID:     daemonID,
		ClientName:   client.ClientString("agentd-conformance", "0.0.0"),
		Capabilities: []string{arp.CapV1, arp.CapWorkspaceLocalWorktree},
		Now:          h.clk.Now,
		Rand:         func() float64 { return 0.5 }, // no jitter
		After:        (&immediate{}).After,
		Logger:       slog.New(h.logs),
		OutboxRetry:  client.Backoff{Attempts: outboxAttempts},
	}
	for _, m := range mods {
		m(&o)
	}
	c, err := client.New(o)
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

// register registers a claude runtime and returns its id and the server
// capabilities.
func (h *harness) register(c *client.Client) (runtimeID string, serverCaps []string) {
	h.t.Helper()
	resp, err := c.Register(context.Background(), arp.RegisterRequest{
		DeviceName: "laptop",
		Runtimes:   []arp.RuntimeReport{{Provider: "claude", Version: "2.1.0", Status: arp.RuntimeAvailable}},
	})
	if err != nil {
		h.t.Fatalf("register: %v", err)
	}
	if len(resp.Runtimes) != 1 || resp.Runtimes[0].Provider != "claude" || resp.Runtimes[0].ID == "" {
		h.t.Fatalf("register runtimes: %+v", resp.Runtimes)
	}
	return resp.Runtimes[0].ID, resp.ServerCapabilities
}

func (h *harness) outbox() *client.Outbox {
	h.t.Helper()
	ob, err := client.OpenOutbox(h.t.TempDir())
	if err != nil {
		h.t.Fatal(err)
	}
	return ob
}

// agent creates an agent bound to the claude runtime of the daemon.
func (h *harness) agent(concurrency int) string {
	return h.fb.CreateAgent(fakeboard.AgentSpec{DaemonID: daemonID, Provider: "claude", Concurrency: concurrency, Brief: "brief"})
}

func subject(id string) arp.Subject { return arp.Subject{Type: "story", ID: id} }

func (h *harness) enqueue(agentID, subj string) string {
	return h.fb.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject(subj), Prompt: "do " + subj})
}

func (h *harness) state(runID string) fakeboard.RunState {
	h.t.Helper()
	st, ok := h.fb.Run(runID)
	if !ok {
		h.t.Fatalf("run %s not found", runID)
	}
	return st
}

// claim claims with max_runs n and fails unless want runs come back.
func (h *harness) claim(c *client.Client, n, want int) []arp.RunAssignment {
	h.t.Helper()
	resp, err := c.Claim(context.Background(), arp.ClaimRequest{MaxRuns: n})
	if err != nil {
		h.t.Fatalf("claim: %v", err)
	}
	if len(resp.Runs) != want {
		h.t.Fatalf("claim(%d): got %d runs, want %d", n, len(resp.Runs), want)
	}
	return resp.Runs
}

// running enqueues one run, claims it and starts it through the client.
func (h *harness) running(c *client.Client, agentID, runtimeID, subj string) arp.RunAssignment {
	h.t.Helper()
	id := h.enqueue(agentID, subj)
	a := h.claim(c, 1, 1)[0]
	if a.Run.ID != id {
		h.t.Fatalf("claimed %s, want %s", a.Run.ID, id)
	}
	if err := c.Start(context.Background(), id, arp.StartRequest{DispatchToken: a.Run.DispatchToken, RuntimeID: runtimeID}); err != nil {
		h.t.Fatalf("start: %v", err)
	}
	return a
}

// setup is the common prologue: fake + client + registered runtime + agent.
func setup(t *testing.T, mods ...func(*fakeboard.Options)) (h *harness, c *client.Client, runtimeID, agentID string) {
	t.Helper()
	h = newHarness(t, mods...)
	c = h.client()
	runtimeID, _ = h.register(c)
	agentID = h.agent(4)
	return h, c, runtimeID, agentID
}

// eventually polls cond (real time) for up to 5 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func strp(s string) *string { return &s }

func problemCode(err error) arp.ErrorCode {
	var e *client.Error
	if errors.As(err, &e) {
		return e.Code()
	}
	return ""
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func containsAll(s string, subs ...string) bool {
	for _, x := range subs {
		if !strings.Contains(s, x) {
			return false
		}
	}
	return true
}
