package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"mime"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dursofabio/agent-daemon/arp"
)

// Response body limits.
const (
	maxSuccessBody = 64 << 20 // claim responses carry prompts and briefs
	maxErrorBody   = 64 << 10
)

// Options configures a Client.
type Options struct {
	// BaseURL is the server origin, e.g. "https://arp.example.com". Paths
	// from package arp (which include /api/arp/v1) are appended to it.
	// Only https is accepted, except for loopback hosts (README §3).
	BaseURL string
	// Token is the device token (dvt_…). It may be empty before pairing and
	// can be replaced later with SetToken.
	Token string
	// DaemonID is the persistent daemon id used in /daemons/{id} paths.
	DaemonID string
	// ClientName is the ARP-Client header, "<name>/<version> (<os>; <arch>)".
	// Default: ClientString("agentd", "dev").
	ClientName string
	// Capabilities are announced in ARP-Capabilities on every request and in
	// the body of /start. arp.CapV1 is added if missing.
	Capabilities []string

	// HTTPClient is used for ordinary requests. Default: a client with a
	// 60 s timeout and its own transport. The wake channel and FetchSkill
	// derive a client without Timeout from it (a stream or a large download
	// must not have a total deadline). After repeated network failures of
	// Heartbeat its CloseIdleConnections is called, so a pooled socket that
	// died with a sleep or a network change is not reused.
	HTTPClient *http.Client

	// Now is the clock (default time.Now).
	Now func() time.Time
	// Rand returns a number in [0, 1), used for jitter (default math/rand/v2).
	Rand func() float64
	// After is time.After by default; tests replace it to skip waits.
	After func(time.Duration) <-chan time.Time

	// Logger receives diagnostics. Default: discard.
	Logger *slog.Logger

	// OnUnauthorized, if set, is called (synchronously) for every 401 with
	// code token_invalid or token_expired: the daemon must stop claiming and
	// ask for a new login (README §4.3). A 401 without such a problem
	// document is transient and does not trigger it.
	OnUnauthorized func(err error)

	// OutboxRetry is the backoff used by Deliver for a terminal report
	// (README §11: 4/8/16/32/64 s). Zero fields take that default.
	OutboxRetry Backoff
	// ReplayMaxBackoff caps the backoff of RunOutbox (default 5 min).
	ReplayMaxBackoff time.Duration

	// DownloadIdleTimeout bounds, for FetchSkill, both the wait for the
	// response headers and every pause between body bytes (default 60 s).
	// There is no total deadline: large bundles on slow links are fine as
	// long as bytes keep coming.
	DownloadIdleTimeout time.Duration
}

// heartbeatNetFailuresBeforeReset is the number of consecutive network
// failures of Heartbeat after which idle keep-alive connections are closed.
const heartbeatNetFailuresBeforeReset = 2

// ClientString formats an ARP-Client value for this OS and architecture.
func ClientString(name, version string) string {
	return fmt.Sprintf("%s/%s (%s; %s)", name, version, runtime.GOOS, runtime.GOARCH)
}

// Client talks ARP v1 to one server on behalf of one daemon. It is safe for
// concurrent use.
//
// Every request carries Authorization (when a token is set), ARP-Client and
// ARP-Capabilities. Failures are returned as *Error; classify them with
// KindOf and the Is* helpers.
type Client struct {
	base       *url.URL
	daemonID   string
	clientName string
	caps       []string
	capsHeader string
	hc         *http.Client
	now        func() time.Time
	rnd        func() float64
	after      func(time.Duration) <-chan time.Time
	log        *slog.Logger
	onUnauth   func(error)
	outboxB    Backoff
	replayMax  time.Duration
	dlIdle     time.Duration

	// hbNetFailures counts consecutive network-level Heartbeat failures.
	hbNetFailures atomic.Int32

	mu    sync.RWMutex
	token string

	recoverMu sync.Mutex
	recovered bool
}

// New validates opts and returns a Client.
func New(opts Options) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(opts.BaseURL, "/"))
	if err != nil {
		return nil, fmt.Errorf("arp client: invalid base URL: %w", err)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopback(u.Hostname()) {
			return nil, fmt.Errorf("arp client: plain http is only allowed for loopback hosts, got %q", u.Host)
		}
	default:
		return nil, fmt.Errorf("arp client: base URL must be https, got %q", opts.BaseURL)
	}
	if u.Host == "" {
		return nil, errors.New("arp client: base URL has no host")
	}
	c := &Client{
		base:       u,
		daemonID:   opts.DaemonID,
		clientName: opts.ClientName,
		hc:         opts.HTTPClient,
		now:        opts.Now,
		rnd:        opts.Rand,
		after:      opts.After,
		log:        opts.Logger,
		onUnauth:   opts.OnUnauthorized,
		token:      opts.Token,
		replayMax:  opts.ReplayMaxBackoff,
		dlIdle:     opts.DownloadIdleTimeout,
	}
	if c.clientName == "" {
		c.clientName = ClientString("agentd", "dev")
	}
	if c.hc == nil {
		// A private transport: CloseIdleConnections must not affect the
		// rest of the process.
		c.hc = &http.Client{Timeout: 60 * time.Second, Transport: http.DefaultTransport.(*http.Transport).Clone()}
	}
	if c.dlIdle <= 0 {
		c.dlIdle = 60 * time.Second
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.rnd == nil {
		c.rnd = rand.Float64
	}
	if c.after == nil {
		c.after = time.After
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	if c.replayMax <= 0 {
		c.replayMax = 5 * time.Minute
	}
	c.caps = append([]string(nil), opts.Capabilities...)
	if !hasCap(c.caps, arp.CapV1) {
		c.caps = append([]string{arp.CapV1}, c.caps...)
	}
	c.capsHeader = strings.Join(c.caps, " ")

	c.outboxB = opts.OutboxRetry
	if c.outboxB.Initial <= 0 {
		c.outboxB.Initial = 4 * time.Second
	}
	if c.outboxB.Max <= 0 {
		c.outboxB.Max = 64 * time.Second
	}
	if c.outboxB.Attempts <= 0 {
		c.outboxB.Attempts = 6 // first try + retries after 4, 8, 16, 32, 64 s
	}
	return c, nil
}

func isLoopback(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func hasCap(caps []string, c string) bool {
	for _, x := range caps {
		if x == c {
			return true
		}
	}
	return false
}

// HasCapability reports whether caps (e.g. server_capabilities) contains c.
// Absent means unsupported (README §10).
func HasCapability(caps []string, c string) bool { return hasCap(caps, c) }

// SetToken replaces the device token (e.g. after a new pairing).
func (c *Client) SetToken(token string) {
	c.mu.Lock()
	c.token = token
	c.mu.Unlock()
}

// Token returns the current device token.
func (c *Client) Token() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.token
}

// DaemonID returns the daemon id used in /daemons/{id} paths.
func (c *Client) DaemonID() string { return c.daemonID }

// Capabilities returns the capabilities this client announces.
func (c *Client) Capabilities() []string { return append([]string(nil), c.caps...) }

func (c *Client) backoff(b Backoff) Backoff {
	if b.Rand == nil {
		b.Rand = c.rnd
	}
	if b.After == nil {
		b.After = c.after
	}
	return b
}

// Retry is the package Retry with this client's jitter source and timer.
func (c *Client) Retry(ctx context.Context, b Backoff, fn func(context.Context) error) error {
	return Retry(ctx, c.backoff(b), fn)
}

func (c *Client) url(path string) string {
	u := *c.base
	return strings.TrimRight(u.String(), "/") + path
}

// header sets the headers every ARP request carries.
func (c *Client) header(h http.Header, auth bool) {
	if auth {
		if t := c.Token(); t != "" {
			h.Set("Authorization", "Bearer "+t)
		}
	}
	h.Set(arp.HeaderClient, c.clientName)
	h.Set(arp.HeaderCapabilities, c.capsHeader)
}

// do performs one request. in is JSON-encoded when non-nil; out, when
// non-nil, receives the decoded 2xx body (an empty body leaves it untouched).
func (c *Client) do(ctx context.Context, method, path string, auth bool, in, out any) error {
	op := method + " " + path
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("arp client: %s: encode request: %w", op, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url(path), body)
	if err != nil {
		return fmt.Errorf("arp client: %s: %w", op, err)
	}
	c.header(req.Header, auth)
	req.Header.Set("Accept", "application/json, "+arp.ProblemContentType)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return &Error{Op: op, Err: err, canceled: ctx.Err() != nil}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		resp.Body.Close()
	}()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil {
			return nil
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxSuccessBody))
		if err != nil {
			return &Error{Op: op, StatusCode: resp.StatusCode, Err: fmt.Errorf("read body: %w", err), canceled: ctx.Err() != nil}
		}
		if len(bytes.TrimSpace(b)) == 0 {
			return nil
		}
		if err := json.Unmarshal(b, out); err != nil {
			return &Error{Op: op, StatusCode: resp.StatusCode, Err: fmt.Errorf("decode body: %w", err)}
		}
		return nil
	}

	return c.responseError(op, resp)
}

// responseError decodes a non-2xx response and calls OnUnauthorized when it
// is a real ARP 401 (token_invalid/token_expired), not a bare 401 from a
// proxy.
func (c *Client) responseError(op string, resp *http.Response) *Error {
	e := c.decodeError(op, resp)
	if c.onUnauth != nil && KindOf(e) == KindUnauthorized {
		c.onUnauth(e)
	}
	return e
}

func (c *Client) decodeError(op string, resp *http.Response) *Error {
	e := &Error{Op: op, StatusCode: resp.StatusCode}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		e.RetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), c.now())
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mt == arp.ProblemContentType || mt == "application/json" {
		var p arp.Problem
		if json.Unmarshal(b, &p) == nil && (p.Code != "" || p.Title != "" || p.Type != "") {
			if p.Status == 0 {
				p.Status = resp.StatusCode
			}
			e.Problem = &p
			return e
		}
	}
	e.Body = excerpt(b)
	return e
}

// excerpt returns a short, valid UTF-8, single-line prefix of b for logs.
func excerpt(b []byte) string {
	const n = 200
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > n {
		s = truncateUTF8(s, n) + "…"
	}
	return strings.ToValidUTF8(s, "")
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// ---- pairing and tokens (README §4) ----

// PairExchange trades a one-time pairing code for a device token. It sends
// no Authorization header. On success the client starts using the new token.
func (c *Client) PairExchange(ctx context.Context, req arp.PairExchangeRequest) (arp.DeviceToken, error) {
	if req.DaemonID == "" {
		req.DaemonID = c.daemonID
	}
	var out arp.DeviceToken
	if err := c.do(ctx, http.MethodPost, arp.PathPairExchange, false, req, &out); err != nil {
		return out, err
	}
	if out.Value != "" {
		c.SetToken(out.Value)
	}
	return out, nil
}

// RenewToken asks the server to extend the device token. ARP v1 forbids
// rotation on renew: the server only extends expires_at (README §4.3). If a
// response nevertheless carries a different token value, the client keeps
// the old token (switching could lock the daemon out if the new value were
// lost), logs a warning and clears Value in the returned struct, so the
// caller never persists it. The daemon does not interpret ExpiresAt.
func (c *Client) RenewToken(ctx context.Context) (arp.DeviceToken, error) {
	var out arp.DeviceToken
	if err := c.do(ctx, http.MethodPost, arp.PathTokensRenew, true, nil, &out); err != nil {
		return out, err
	}
	if out.Value != "" && out.Value != c.Token() {
		c.log.Warn("token renew returned a different token; ignoring it and keeping the current one (ARP v1 does not rotate on renew)")
	}
	out.Value = ""
	return out, nil
}

// RevokeToken invalidates the device token (logout).
func (c *Client) RevokeToken(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, arp.PathTokensRevoke, true, nil, nil)
}

// ---- daemon (README §6) ----

// Register registers or refreshes the daemon and its runtimes. DaemonID is
// filled from Options when empty. Register never calls recover-orphans: use
// Recover once per process start (lesson 24).
func (c *Client) Register(ctx context.Context, req arp.RegisterRequest) (arp.RegisterResponse, error) {
	if req.DaemonID == "" {
		req.DaemonID = c.daemonID
	}
	var out arp.RegisterResponse
	err := c.do(ctx, http.MethodPost, arp.PathDaemonsRegister, true, req, &out)
	return out, err
}

// Heartbeat reports liveness and returns commands. Unknown command types
// are passed through; callers MUST ignore them.
//
// After heartbeatNetFailuresBeforeReset consecutive network-level failures
// (no HTTP response at all) the idle keep-alive connections of the HTTP
// client are closed: after a laptop sleep or a network change a dead pooled
// socket could otherwise delay recovery.
func (c *Client) Heartbeat(ctx context.Context, req arp.HeartbeatRequest) (arp.HeartbeatResponse, error) {
	var out arp.HeartbeatResponse
	err := c.do(ctx, http.MethodPost, arp.PathHeartbeat(c.daemonID), true, req, &out)
	c.noteHeartbeat(ctx, err)
	return out, err
}

// noteHeartbeat counts network-level heartbeat failures. A request cut by
// the caller's deadline counts (a dead pooled socket usually hangs rather
// than failing fast); an explicit cancellation does not.
func (c *Client) noteHeartbeat(ctx context.Context, err error) {
	var e *Error
	switch {
	case err == nil, errors.As(err, &e) && e.StatusCode != 0:
		// Any HTTP answer proves the path to the server works.
		c.hbNetFailures.Store(0)
		return
	case e == nil || errors.Is(ctx.Err(), context.Canceled):
		return
	}
	if c.hbNetFailures.Add(1) >= heartbeatNetFailuresBeforeReset {
		c.hbNetFailures.Store(0)
		c.log.Debug("heartbeat: repeated network failures, closing idle connections", "err", err)
		c.hc.CloseIdleConnections()
	}
}

// Deregister marks the daemon's runtimes offline (graceful shutdown).
func (c *Client) Deregister(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, arp.PathDeregister(c.daemonID), true, nil, nil)
}

// Claim asks for up to req.MaxRuns runs. The caller MUST have reserved that
// many execution slots before calling (README §6.3). A lost response is a
// transient error: the server redelivers the runs after redelivery_after_s
// with a new dispatch token (lesson 21), so the caller just claims again.
func (c *Client) Claim(ctx context.Context, req arp.ClaimRequest) (arp.ClaimResponse, error) {
	var out arp.ClaimResponse
	if req.MaxRuns < 0 || req.MaxRuns > arp.MaxClaimRuns {
		return out, fmt.Errorf("arp client: max_runs must be in [0, %d], got %d", arp.MaxClaimRuns, req.MaxRuns)
	}
	err := c.do(ctx, http.MethodPost, arp.PathClaim(c.daemonID), true, req, &out)
	return out, err
}

// ---- run lifecycle (README §6.4, §8, §11) ----

// PrepareLease extends the prepare lease while the workspace is prepared.
func (c *Client) PrepareLease(ctx context.Context, runID, dispatchToken string) (arp.PrepareLeaseResponse, error) {
	var out arp.PrepareLeaseResponse
	err := c.do(ctx, http.MethodPost, arp.PathPrepareLease(runID), true, arp.FencedRequest{DispatchToken: dispatchToken}, &out)
	return out, err
}

// Start moves the run to running. Capabilities are sent in the body as well
// as in the header (README §6.4); when req.Capabilities is nil the client's
// own are used. The agent MUST NOT be launched unless Start succeeds; on
// IsStaleDispatch the caller cleans up and sends nothing else.
func (c *Client) Start(ctx context.Context, runID string, req arp.StartRequest) error {
	if req.Capabilities == nil {
		req.Capabilities = c.Capabilities()
	}
	return c.do(ctx, http.MethodPost, arp.PathStart(runID), true, req, nil)
}

// Status is the cancellation poll. Use PollActionOf to decide what to do
// with the answer: a terminal status or a 404 not_found stop the agent at
// once without cancel-ack; network errors, 5xx and a bare 404 MUST NOT stop
// the agent.
func (c *Client) Status(ctx context.Context, runID string) (arp.StatusResponse, error) {
	var out arp.StatusResponse
	err := c.do(ctx, http.MethodGet, arp.PathStatus(runID), true, nil, &out)
	return out, err
}

// AppendEvents posts one batch as is. Prefer EventBatcher, which assigns
// seq, enforces limits and redacts.
func (c *Client) AppendEvents(ctx context.Context, runID string, req arp.EventsRequest) (arp.EventsResponse, error) {
	var out arp.EventsResponse
	err := c.do(ctx, http.MethodPost, arp.PathEvents(runID), true, req, &out)
	return out, err
}

// PutUsage sends a cumulative usage snapshot (overwrite semantics).
func (c *Client) PutUsage(ctx context.Context, runID string, req arp.UsageRequest) error {
	return c.do(ctx, http.MethodPut, arp.PathUsage(runID), true, req, nil)
}

// PutSession pins the provider session id.
func (c *Client) PutSession(ctx context.Context, runID string, req arp.SessionRequest) error {
	return c.do(ctx, http.MethodPut, arp.PathSession(runID), true, req, nil)
}

// Complete sends a terminal success once, without outbox or retries. The
// daemon should use CompleteRun or Deliver instead.
func (c *Client) Complete(ctx context.Context, runID string, req arp.CompleteRequest) (arp.TerminalState, error) {
	var out arp.TerminalState
	err := c.do(ctx, http.MethodPost, arp.PathComplete(runID), true, req, &out)
	return out, err
}

// Fail sends a terminal failure once. Message is cut to arp.MaxFailMessage
// bytes on a UTF-8 boundary.
func (c *Client) Fail(ctx context.Context, runID string, req arp.FailRequest) (arp.TerminalState, error) {
	req.Message = truncateUTF8(req.Message, arp.MaxFailMessage)
	var out arp.TerminalState
	err := c.do(ctx, http.MethodPost, arp.PathFail(runID), true, req, &out)
	return out, err
}

// CancelAck confirms a cancellation once.
func (c *Client) CancelAck(ctx context.Context, runID string, req arp.CancelAckRequest) (arp.TerminalState, error) {
	var out arp.TerminalState
	err := c.do(ctx, http.MethodPost, arp.PathCancelAck(runID), true, req, &out)
	return out, err
}

func (c *Client) recoverOrphans(ctx context.Context, req arp.RecoverOrphansRequest) (arp.RecoverOrphansResponse, error) {
	var out arp.RecoverOrphansResponse
	err := c.do(ctx, http.MethodPost, arp.PathRecoverOrphans(c.daemonID), true, req, &out)
	return out, err
}
