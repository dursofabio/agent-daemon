package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
)

func TestNewRejectsInsecureBaseURL(t *testing.T) {
	for _, u := range []string{"http://arp.example.com", "ftp://x", "https://", "::"} {
		if _, err := New(Options{BaseURL: u}); err == nil {
			t.Errorf("New(%q) accepted", u)
		}
	}
	for _, u := range []string{"https://arp.example.com", "http://127.0.0.1:8080", "http://localhost:1", "http://[::1]:9"} {
		if _, err := New(Options{BaseURL: u}); err != nil {
			t.Errorf("New(%q): %v", u, err)
		}
	}
}

// Every daemon-side endpoint sends Authorization (except pairing),
// ARP-Client and ARP-Capabilities, and uses the arp path helpers.
func TestHeadersOnEveryCall(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/start"), strings.HasSuffix(r.URL.Path, "/usage"),
			strings.HasSuffix(r.URL.Path, "/session"), strings.HasSuffix(r.URL.Path, "/revoke"),
			strings.HasSuffix(r.URL.Path, "/deregister"):
			w.WriteHeader(http.StatusNoContent)
		default:
			writeJSON(w, 200, map[string]any{"status": "completed"})
		}
	})
	c := newTestClient(t, srv.URL, nil)
	ctx := context.Background()
	run := "01934f6e-0000-7000-8000-0000000000aa"
	type call struct {
		path string
		fn   func() error
	}
	calls := []call{
		{arp.PathTokensRenew, func() error { _, err := c.RenewToken(ctx); return err }},
		{arp.PathTokensRevoke, func() error { return c.RevokeToken(ctx) }},
		{arp.PathDaemonsRegister, func() error { _, err := c.Register(ctx, arp.RegisterRequest{DeviceName: "d"}); return err }},
		{arp.PathHeartbeat(testDaemonID), func() error { _, err := c.Heartbeat(ctx, arp.HeartbeatRequest{}); return err }},
		{arp.PathRecoverOrphans(testDaemonID), func() error {
			_, err := c.recoverOrphans(ctx, arp.RecoverOrphansRequest{})
			return err
		}},
		{arp.PathDeregister(testDaemonID), func() error { return c.Deregister(ctx) }},
		{arp.PathClaim(testDaemonID), func() error { _, err := c.Claim(ctx, arp.ClaimRequest{MaxRuns: 1}); return err }},
		{arp.PathPrepareLease(run), func() error { _, err := c.PrepareLease(ctx, run, "dt"); return err }},
		{arp.PathStart(run), func() error { return c.Start(ctx, run, arp.StartRequest{DispatchToken: "dt", RuntimeID: "rt"}) }},
		{arp.PathStatus(run), func() error { _, err := c.Status(ctx, run); return err }},
		{arp.PathEvents(run), func() error { _, err := c.AppendEvents(ctx, run, arp.EventsRequest{DispatchToken: "dt"}); return err }},
		{arp.PathUsage(run), func() error { return c.PutUsage(ctx, run, arp.UsageRequest{DispatchToken: "dt"}) }},
		{arp.PathSession(run), func() error {
			return c.PutSession(ctx, run, arp.SessionRequest{DispatchToken: "dt", SessionID: "s"})
		}},
		{arp.PathComplete(run), func() error { _, err := c.Complete(ctx, run, arp.CompleteRequest{DispatchToken: "dt"}); return err }},
		{arp.PathFail(run), func() error {
			_, err := c.Fail(ctx, run, arp.FailRequest{DispatchToken: "dt", FailureReason: arp.FailAgentError})
			return err
		}},
		{arp.PathCancelAck(run), func() error { _, err := c.CancelAck(ctx, run, arp.CancelAckRequest{DispatchToken: "dt"}); return err }},
	}
	for _, cl := range calls {
		if err := cl.fn(); err != nil {
			t.Fatalf("%s: %v", cl.path, err)
		}
	}
	reqs := srv.Requests()
	if len(reqs) != len(calls) {
		t.Fatalf("got %d requests, want %d", len(reqs), len(calls))
	}
	for i, r := range reqs {
		if r.Path != calls[i].path {
			t.Errorf("request %d: path %s, want %s", i, r.Path, calls[i].path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
			t.Errorf("%s: Authorization %q", r.Path, got)
		}
		if got := r.Header.Get(arp.HeaderClient); got != testClient {
			t.Errorf("%s: ARP-Client %q", r.Path, got)
		}
		if got := r.Header.Get(arp.HeaderCapabilities); got != "arp.v1 workspace.local_worktree" {
			t.Errorf("%s: ARP-Capabilities %q", r.Path, got)
		}
	}

	// README §6.4: /start carries the capabilities in the body too.
	var start arp.StartRequest
	for _, r := range reqs {
		if r.Path == arp.PathStart(run) {
			if err := json.Unmarshal(r.Body, &start); err != nil {
				t.Fatal(err)
			}
		}
	}
	if strings.Join(start.Capabilities, " ") != "arp.v1 workspace.local_worktree" {
		t.Errorf("start body capabilities = %v", start.Capabilities)
	}
}

func TestPairExchangeHasNoBearerAndAdoptsToken(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"device_token": "dvt_newtoken12345678", "expires_at": "2027-03-01T00:00:00.000Z"})
	})
	c := newTestClient(t, srv.URL, func(o *Options) { o.Token = "" })
	tok, err := c.PairExchange(context.Background(), arp.PairExchangeRequest{Code: "c", CodeVerifier: "v", DeviceName: "d"})
	if err != nil {
		t.Fatal(err)
	}
	r := srv.Requests()[0]
	if r.Header.Get("Authorization") != "" || r.Header.Get(arp.HeaderClient) == "" {
		t.Errorf("pair headers: %v", r.Header)
	}
	var body arp.PairExchangeRequest
	_ = json.Unmarshal(r.Body, &body)
	if body.DaemonID != testDaemonID {
		t.Errorf("daemon_id = %q", body.DaemonID)
	}
	if tok.Value != "dvt_newtoken12345678" || c.Token() != tok.Value {
		t.Errorf("token not adopted: %q / %q", tok.Value, c.Token())
	}
}

func TestRenewTokenRotation(t *testing.T) {
	var rotated atomic.Bool
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if rotated.Load() {
			writeJSON(w, 200, map[string]any{"device_token": "dvt_rotated123456789", "expires_at": "2027-03-01T00:00:00.000Z"})
			return
		}
		writeJSON(w, 200, map[string]any{"expires_at": "2027-03-01T00:00:00.000Z"})
	})
	c := newTestClient(t, srv.URL, nil)
	if _, err := c.RenewToken(context.Background()); err != nil || c.Token() != testToken {
		t.Fatalf("unrotated renew changed token: %v %q", err, c.Token())
	}
	rotated.Store(true)
	if _, err := c.RenewToken(context.Background()); err != nil || c.Token() != "dvt_rotated123456789" {
		t.Fatalf("rotation not adopted: %v %q", err, c.Token())
	}
}

func TestProblemDecoding(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, http.StatusConflict, arp.CodeStaleDispatch)
	})
	c := newTestClient(t, srv.URL, nil)
	err := c.Start(context.Background(), "r1", arp.StartRequest{DispatchToken: "old"})
	if !IsStaleDispatch(err) {
		t.Fatalf("want stale dispatch, got %v", err)
	}
	var p *arp.Problem
	if !errors.As(err, &p) || p.Code != arp.CodeStaleDispatch || p.Status != 409 {
		t.Fatalf("errors.As problem: %+v", p)
	}
	if IsRetryable(err) || !IsPermanent(err) {
		t.Errorf("stale dispatch must not be retried")
	}
}

func TestNonJSONErrorBody(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html><body><h1>502 Bad Gateway</h1></body></html>"))
	})
	c := newTestClient(t, srv.URL, nil)
	_, err := c.Heartbeat(context.Background(), arp.HeartbeatRequest{})
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("want *Error, got %T %v", err, err)
	}
	if e.Problem != nil || e.StatusCode != 502 || !strings.Contains(e.Body, "502 Bad Gateway") {
		t.Errorf("unexpected error %+v", e)
	}
	if KindOf(err) != KindTransient || !IsRetryable(err) {
		t.Errorf("502 must be transient, got %v", KindOf(err))
	}
	// A JSON content type with a garbage body is still handled.
	srv2 := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", arp.ProblemContentType)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("{oops"))
	})
	c2 := newTestClient(t, srv2.URL, nil)
	if _, err := c2.Status(context.Background(), "r"); !IsNotFound(err) {
		t.Errorf("404 with broken body: %v", err)
	}
}

func TestRetryAfterParsing(t *testing.T) {
	clock := newFakeClock()
	var hdr atomic.Value
	var status atomic.Int64
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", hdr.Load().(string))
		writeProblem(w, int(status.Load()), arp.CodeRateLimited)
	})
	c := newTestClient(t, srv.URL, func(o *Options) { o.Now = clock.Now })
	cases := []struct {
		status int
		hdr    string
		want   time.Duration
	}{
		{429, "7", 7 * time.Second},
		{503, clock.Now().Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second},
		{429, "garbage", 0},
		{429, "-3", 0},
	}
	for _, tc := range cases {
		status.Store(int64(tc.status))
		hdr.Store(tc.hdr)
		_, err := c.Claim(context.Background(), arp.ClaimRequest{MaxRuns: 1})
		got, _ := RetryAfter(err)
		if got != tc.want {
			t.Errorf("Retry-After %q (%d): got %v, want %v", tc.hdr, tc.status, got, tc.want)
		}
		if !IsRetryable(err) {
			t.Errorf("%d must be retryable", tc.status)
		}
	}
}

func TestKindOfStatus(t *testing.T) {
	cases := []struct {
		status int
		code   arp.ErrorCode
		want   Kind
	}{
		{400, arp.CodeInvalidRequest, KindInvalidRequest},
		{401, arp.CodeTokenExpired, KindUnauthorized},
		{403, arp.CodeRuntimeNotOwned, KindForbidden},
		{403, arp.CodeForbidden, KindForbidden},
		{404, arp.CodeNotFound, KindNotFound},
		{408, "", KindTransient},
		{409, arp.CodeStaleDispatch, KindStaleDispatch},
		{409, arp.CodeInvalidTransition, KindInvalidTransition},
		{409, "", KindInvalidTransition},
		{410, "", KindRejected},
		{422, arp.CodeCapabilityRequired, KindCapabilityRequired},
		{429, arp.CodeRateLimited, KindRateLimited},
		{500, "", KindTransient},
		{504, "", KindTransient},
	}
	for _, tc := range cases {
		err := &Error{StatusCode: tc.status, Problem: &arp.Problem{Status: tc.status, Code: tc.code}}
		if got := KindOf(err); got != tc.want {
			t.Errorf("%d %s: got %v, want %v", tc.status, tc.code, got, tc.want)
		}
	}
	if KindOf(nil) != KindNone || KindOf(context.Canceled) != KindCanceled || KindOf(errors.New("x")) != KindOther {
		t.Error("non-HTTP kinds")
	}
}

func TestOnUnauthorizedHook(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, http.StatusUnauthorized, arp.CodeTokenInvalid)
	})
	var got error
	c := newTestClient(t, srv.URL, func(o *Options) { o.OnUnauthorized = func(err error) { got = err } })
	_, err := c.Heartbeat(context.Background(), arp.HeartbeatRequest{})
	if !IsUnauthorized(err) || !IsUnauthorized(got) {
		t.Fatalf("err=%v hook=%v", err, got)
	}
}

// Lesson 21: a claim whose response is lost is a transient error; the
// client never fabricates assignments and the caller simply claims again
// (the server redelivers after redelivery_after_s).
func TestClaimLostResponseLesson21(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("no hijacker")
			return
		}
		conn, _, _ := hj.Hijack()
		conn.Close()
	})
	c := newTestClient(t, srv.URL, nil)
	resp, err := c.Claim(context.Background(), arp.ClaimRequest{MaxRuns: 2})
	if !IsRetryable(err) || len(resp.Runs) != 0 {
		t.Fatalf("lost claim response: runs=%d err=%v kind=%v", len(resp.Runs), err, KindOf(err))
	}
	if _, err := c.Claim(context.Background(), arp.ClaimRequest{MaxRuns: 33}); err == nil {
		t.Error("max_runs above 32 accepted")
	}
}

func TestCanceledContextIsNotTransient(t *testing.T) {
	block := make(chan struct{})
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) { <-block })
	defer close(block)
	c := newTestClient(t, srv.URL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := c.Status(ctx, "r")
	if KindOf(err) != KindCanceled || IsRetryable(err) {
		t.Fatalf("got kind %v (%v)", KindOf(err), err)
	}
}

func TestRetry(t *testing.T) {
	ar := &afterRecorder{}
	b := Backoff{Initial: time.Second, Max: 4 * time.Second, Attempts: 5, Rand: noJitter, After: ar.After}
	n := 0
	err := Retry(context.Background(), b, func(context.Context) error {
		n++
		if n < 5 {
			return &Error{StatusCode: 503}
		}
		return nil
	})
	if err != nil || n != 5 {
		t.Fatalf("err=%v n=%d", err, n)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second}
	if got := ar.Delays(); !equalDurations(got, want) {
		t.Errorf("delays %v, want %v", got, want)
	}

	// Retry-After longer than the backoff wins.
	ar2 := &afterRecorder{}
	b.After = ar2.After
	n = 0
	_ = Retry(context.Background(), b, func(context.Context) error {
		n++
		if n == 1 {
			return &Error{StatusCode: 429, RetryAfter: 9 * time.Second}
		}
		return nil
	})
	if got := ar2.Delays(); len(got) != 1 || got[0] != 9*time.Second {
		t.Errorf("Retry-After not honored: %v", got)
	}

	// Non-retryable errors stop at once.
	n = 0
	err = Retry(context.Background(), b, func(context.Context) error { n++; return &Error{StatusCode: 400} })
	if n != 1 || KindOf(err) != KindInvalidRequest {
		t.Errorf("400 retried: n=%d", n)
	}

	// Attempts exhausted returns the last error.
	n = 0
	err = Retry(context.Background(), b, func(context.Context) error { n++; return &Error{StatusCode: 500} })
	if n != 5 || !IsRetryable(err) {
		t.Errorf("n=%d err=%v", n, err)
	}

	// Context cancellation stops the waits.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	n = 0
	_ = Retry(ctx, Backoff{Initial: time.Hour}, func(context.Context) error { n++; return &Error{StatusCode: 500} })
	if n != 1 {
		t.Errorf("retried after cancel: n=%d", n)
	}
}

func TestBackoffJitterBounds(t *testing.T) {
	b := Backoff{Initial: time.Second, Max: 30 * time.Second}
	for _, r := range []float64{0, 0.25, 0.999999} {
		b.Rand = func() float64 { return r }
		for n := 0; n < 10; n++ {
			base := time.Second << n
			if base > 30*time.Second {
				base = 30 * time.Second
			}
			d := b.Delay(n)
			if d < time.Duration(float64(base)*0.8)-1 || d > time.Duration(float64(base)*1.2)+1 {
				t.Errorf("Delay(%d) with r=%v = %v, base %v", n, r, d, base)
			}
		}
	}
}

func equalDurations(a, b []time.Duration) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
