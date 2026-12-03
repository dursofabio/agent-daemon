package fakeboard_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/fakeboard"
)

const (
	testClient = "agentd-test/0.0.1 (darwin; arm64)"
	testCaps   = "arp.v1 workspace.local_worktree"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock {
	return &clock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)}
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type env struct {
	t        *testing.T
	clk      *clock
	srv      *fakeboard.Server
	hs       *httptest.Server
	daemonID string
	token    string
	caps     string
}

func newEnv(t *testing.T, mods ...func(*fakeboard.Options)) *env {
	t.Helper()
	clk := newClock()
	opts := fakeboard.Options{Now: clk.Now, WakeKeepalive: 20 * time.Millisecond}
	for _, m := range mods {
		m(&opts)
	}
	srv := fakeboard.New(opts)
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	t.Cleanup(srv.Close) // runs first: ends wake streams before hs.Close waits
	e := &env{t: t, clk: clk, srv: srv, hs: hs, daemonID: "0193a000-0000-7000-8000-000000000001", caps: testCaps}
	e.token = srv.AddDevice(e.daemonID)
	return e
}

// call performs a request with the mandatory daemon headers. body may be a
// string (raw JSON) or a value to marshal. out is decoded on 2xx.
func (e *env) call(method, path, token string, body, out any) (int, arp.Problem) {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = bytes.NewBufferString(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.hs.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set(arp.HeaderClient, testClient)
	req.Header.Set(arp.HeaderCapabilities, e.caps)
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var p arp.Problem
	if resp.StatusCode >= 300 {
		if ct := resp.Header.Get("Content-Type"); ct != arp.ProblemContentType {
			e.t.Fatalf("%s %s: error with content type %q: %s", method, path, ct, raw)
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			e.t.Fatalf("problem: %v: %s", err, raw)
		}
		return resp.StatusCode, p
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			e.t.Fatalf("%s %s: decode: %v: %s", method, path, err, raw)
		}
	}
	return resp.StatusCode, p
}

// must performs call and fails unless the status is want.
func (e *env) must(want int, method, path, token string, body, out any) {
	e.t.Helper()
	if st, p := e.call(method, path, token, body, out); st != want {
		e.t.Fatalf("%s %s: status %d (%s %s), want %d", method, path, st, p.Code, p.Detail, want)
	}
}

// fails performs call and checks the error status and code.
func (e *env) fails(status int, code arp.ErrorCode, method, path, token string, body any) {
	e.t.Helper()
	st, p := e.call(method, path, token, body, nil)
	if st != status || p.Code != code {
		e.t.Fatalf("%s %s: got %d %q (%s), want %d %q", method, path, st, p.Code, p.Detail, status, code)
	}
}

func (e *env) register(providers ...string) map[string]string {
	e.t.Helper()
	if len(providers) == 0 {
		providers = []string{"claude"}
	}
	req := arp.RegisterRequest{DaemonID: e.daemonID, DeviceName: "laptop"}
	for _, p := range providers {
		req.Runtimes = append(req.Runtimes, arp.RuntimeReport{Provider: p, Version: "1.0.0", Status: arp.RuntimeAvailable})
	}
	var resp arp.RegisterResponse
	e.must(200, "POST", arp.PathDaemonsRegister, e.token, req, &resp)
	ids := map[string]string{}
	for _, rt := range resp.Runtimes {
		ids[rt.Provider] = rt.ID
	}
	return ids
}

func (e *env) heartbeat(runtimeIDs []string, active ...string) arp.HeartbeatResponse {
	e.t.Helper()
	req := arp.HeartbeatRequest{ActiveRunIDs: active}
	for _, id := range runtimeIDs {
		req.Runtimes = append(req.Runtimes, arp.HeartbeatRuntime{ID: id, Status: arp.RuntimeAvailable})
	}
	var resp arp.HeartbeatResponse
	e.must(200, "POST", arp.PathHeartbeat(e.daemonID), e.token, req, &resp)
	return resp
}

func (e *env) claim(maxRuns int) []arp.RunAssignment {
	e.t.Helper()
	var resp arp.ClaimResponse
	e.must(200, "POST", arp.PathClaim(e.daemonID), e.token, arp.ClaimRequest{MaxRuns: maxRuns}, &resp)
	return resp.Runs
}

func (e *env) start(a arp.RunAssignment, runtimeID string) {
	e.t.Helper()
	e.must(200, "POST", arp.PathStart(a.Run.ID), e.token,
		arp.StartRequest{DispatchToken: a.Run.DispatchToken, RuntimeID: runtimeID}, nil)
}

func (e *env) state(runID string) fakeboard.RunState {
	e.t.Helper()
	st, ok := e.srv.Run(runID)
	if !ok {
		e.t.Fatalf("run %s not found", runID)
	}
	return st
}

// setup registers the daemon with a claude runtime and creates one agent.
func setup(t *testing.T, mods ...func(*fakeboard.Options)) (e *env, agentID, runtimeID string) {
	t.Helper()
	e = newEnv(t, mods...)
	agentID = e.srv.CreateAgent(fakeboard.AgentSpec{DaemonID: e.daemonID, Provider: "claude"})
	runtimeID = e.register()["claude"]
	return e, agentID, runtimeID
}

func subject(id string) arp.Subject { return arp.Subject{Type: "story", ID: id} }

// running enqueues, claims and starts one run.
func running(e *env, agentID, runtimeID, subj string) arp.RunAssignment {
	e.t.Helper()
	id := e.srv.Enqueue(fakeboard.RunSpec{AgentID: agentID, Subject: subject(subj), Prompt: "do it"})
	runs := e.claim(1)
	if len(runs) != 1 || runs[0].Run.ID != id {
		e.t.Fatalf("claim: got %d runs, want run %s", len(runs), id)
	}
	e.start(runs[0], runtimeID)
	return runs[0]
}

func strp(s string) *string { return &s }

func newRawRequest(t *testing.T, e *env, method, path, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, e.hs.URL+path, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set(arp.HeaderClient, testClient)
	req.Header.Set(arp.HeaderCapabilities, e.caps)
	return req
}

func doRaw(t *testing.T, req *http.Request) int {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}
