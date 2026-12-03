package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/dursofabio/agent-daemon/arp"
)

// WakeTransport is the transport of the wake channel (README §9).
type WakeTransport string

const (
	WakeNone      WakeTransport = ""
	WakeSSE       WakeTransport = "sse"
	WakeWebSocket WakeTransport = "websocket"
)

// SelectWakeTransport picks the transport from the server capabilities:
// wake.sse if announced, else wake.websocket, else WakeNone (polling only).
func SelectWakeTransport(serverCaps []string) WakeTransport {
	switch {
	case hasCap(serverCaps, arp.CapWakeSSE):
		return WakeSSE
	case hasCap(serverCaps, arp.CapWakeWebSocket):
		return WakeWebSocket
	}
	return WakeNone
}

// ErrNoWakeTransport is returned by RunWake when the server announced no
// wake transport: the daemon relies on polling alone.
var ErrNoWakeTransport = errors.New("arp client: server announced no wake transport")

// errWakeSubprotocol: the server did not select arp.wake.v1.
var errWakeSubprotocol = errors.New("arp client: wake server did not select subprotocol " + arp.WakeSubprotocol)

// maxWakeMessage bounds one wake message (SSE line or WebSocket frame).
const maxWakeMessage = 64 << 10

// WakeOptions configures RunWake.
type WakeOptions struct {
	// ServerCapabilities selects the transport (see SelectWakeTransport).
	ServerCapabilities []string
	// Keepalive is wake.keepalive_s (default 25 s). The connection is
	// considered dead after 2×Keepalive without bytes (SSE) or frames
	// (WebSocket, pings included).
	Keepalive time.Duration
	// MinBackoff, MaxBackoff: reconnection backoff, default 1 s → 30 s,
	// ±20% jitter.
	MinBackoff time.Duration
	MaxBackoff time.Duration
	// StableAfter: the backoff is reset only if the connection stayed up
	// at least this long after ready (default 10 s).
	StableAfter time.Duration

	// OnMessage receives ready, run.available and daemon.refresh, from the
	// reader goroutine; it must not block. Unknown names are not delivered.
	// A ready after a reconnection is the cue for the recovery of §9.3
	// (claim, outbox replay, status poll of active runs).
	OnMessage func(arp.WakeMessage)
}

// RunWake keeps the wake channel open until ctx ends, reconnecting with
// backoff. It returns ctx's error, ErrNoWakeTransport, or a permanent
// error (401, 403, 404: the transport is unsupported or the token is
// wrong); polling must continue in every case.
//
// The wake channel never carries claims: it only signals the caller.
func (c *Client) RunWake(ctx context.Context, opts WakeOptions) error {
	tr := SelectWakeTransport(opts.ServerCapabilities)
	if tr == WakeNone {
		return ErrNoWakeTransport
	}
	if opts.Keepalive <= 0 {
		opts.Keepalive = 25 * time.Second
	}
	if opts.MinBackoff <= 0 {
		opts.MinBackoff = time.Second
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = 30 * time.Second
	}
	if opts.StableAfter <= 0 {
		opts.StableAfter = 10 * time.Second
	}
	b := c.backoff(Backoff{Initial: opts.MinBackoff, Max: opts.MaxBackoff})
	n := 0
	for {
		var readyAt time.Time
		onReady := func() { readyAt = c.now() }
		var err error
		if tr == WakeSSE {
			err = c.serveSSE(ctx, opts, onReady)
		} else {
			err = c.serveWebSocket(ctx, opts, onReady)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch KindOf(err) {
		case KindUnauthorized, KindForbidden, KindNotFound:
			return err
		}
		if !readyAt.IsZero() && c.now().Sub(readyAt) >= opts.StableAfter {
			n = 0
		}
		d := b.Delay(n)
		n++
		c.log.Debug("wake: reconnecting", "transport", string(tr), "after", d, "err", err)
		if err := b.sleep(ctx, d); err != nil {
			return err
		}
	}
}

// streamClient derives a client without Timeout: a long-lived stream must
// not have a total deadline. Liveness is enforced by the watchdog.
func (c *Client) streamClient() *http.Client {
	hc := *c.hc
	hc.Timeout = 0
	return &hc
}

// watchdog cancels a connection after a period of silence.
type watchdog struct {
	d     time.Duration
	t     *time.Timer
	mu    sync.Mutex
	fired bool
}

func newWatchdog(d time.Duration, cancel context.CancelFunc) *watchdog {
	w := &watchdog{d: d}
	w.t = time.AfterFunc(d, func() {
		w.mu.Lock()
		w.fired = true
		w.mu.Unlock()
		cancel()
	})
	return w
}

func (w *watchdog) feed() { w.t.Reset(w.d) }
func (w *watchdog) stop() { w.t.Stop() }
func (w *watchdog) expired() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.fired
}

var errWakeDead = errors.New("arp client: wake channel silent for 2×keepalive")

func deliver(opts WakeOptions, m arp.WakeMessage, onReady func()) {
	switch m.Event {
	case arp.WakeReady:
		onReady()
	case arp.WakeRunAvailable, arp.WakeDaemonRefresh:
	default:
		return // unknown names are ignored
	}
	if len(m.Data) == 0 || string(m.Data) == "null" || !json.Valid(m.Data) {
		m.Data = json.RawMessage("{}")
	}
	if opts.OnMessage != nil {
		opts.OnMessage(m)
	}
}

// ---- SSE ----

func (c *Client) serveSSE(ctx context.Context, opts WakeOptions, onReady func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Started before Do so a server that never sends headers is caught too.
	wd := newWatchdog(2*opts.Keepalive, cancel)
	defer wd.stop()

	op := http.MethodGet + " " + arp.PathWake(c.daemonID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(arp.PathWake(c.daemonID)), nil)
	if err != nil {
		return err
	}
	c.header(req.Header, true)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-store")
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := c.streamClient().Do(req)
	if err != nil {
		if wd.expired() {
			return errWakeDead
		}
		return &Error{Op: op, Err: err, canceled: ctx.Err() != nil}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e := c.decodeError(op, resp)
		if e.StatusCode == http.StatusUnauthorized && c.onUnauth != nil {
			c.onUnauth(e)
		}
		return e
	}
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "text/event-stream" {
		return fmt.Errorf("arp client: wake: unexpected content type %q", resp.Header.Get("Content-Type"))
	}
	err = parseSSE(&feedReader{r: resp.Body, wd: wd}, func(m arp.WakeMessage) { deliver(opts, m, onReady) })
	if wd.expired() {
		return errWakeDead
	}
	if err == nil {
		err = io.EOF
	}
	return err
}

// feedReader resets the watchdog on every read that returns bytes.
type feedReader struct {
	r  io.Reader
	wd *watchdog
}

func (f *feedReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if n > 0 {
		f.wd.feed()
	}
	return n, err
}

// parseSSE reads a text/event-stream and calls fn for each dispatched
// event. It understands "event:", "data:" (multiple lines joined with \n),
// comments and CR, LF or CRLF line endings; "id:" and "retry:" are ignored
// (README §9.2: the backoff of §9.3 applies). It returns the read error
// (nil at a clean EOF).
func parseSSE(r io.Reader, fn func(arp.WakeMessage)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), maxWakeMessage)
	sc.Split(scanSSELines)
	var event string
	var data []byte
	hasData := false
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			if hasData || event != "" {
				name := event
				if name == "" {
					name = "message"
				}
				fn(arp.WakeMessage{Event: name, Data: json.RawMessage(bytes.Clone(data))})
			}
			event, data, hasData = "", data[:0], false
			continue
		}
		if line[0] == ':' {
			continue // comment / keepalive
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			event = string(value)
		case "data":
			if hasData {
				data = append(data, '\n')
			}
			data = append(data, value...)
			hasData = true
		}
	}
	return sc.Err()
}

// scanSSELines splits on CRLF, LF or CR.
func scanSSELines(data []byte, atEOF bool) (int, []byte, error) {
	for i, b := range data {
		switch b {
		case '\n':
			return i + 1, data[:i], nil
		case '\r':
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					return i + 2, data[:i], nil
				}
				return i + 1, data[:i], nil
			}
			if atEOF {
				return i + 1, data[:i], nil
			}
			return 0, nil, nil // need one more byte to tell CR from CRLF
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// ---- WebSocket ----

func (c *Client) serveWebSocket(ctx context.Context, opts WakeOptions, onReady func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wd := newWatchdog(2*opts.Keepalive, cancel)
	defer wd.stop()

	h := http.Header{}
	c.header(h, true)
	conn, resp, err := websocket.Dial(ctx, c.url(arp.PathWake(c.daemonID)), &websocket.DialOptions{
		HTTPClient:   c.streamClient(),
		HTTPHeader:   h,
		Subprotocols: []string{arp.WakeSubprotocol},
		// Server pings count as liveness. coder/websocket only processes
		// control frames while a Read is pending, which the loop below
		// guarantees. Returning true lets the library answer with a pong.
		OnPingReceived: func(context.Context, []byte) bool { wd.feed(); return true },
		OnPongReceived: func(context.Context, []byte) { wd.feed() },
	})
	if err != nil {
		if wd.expired() {
			return errWakeDead
		}
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			if resp.Body != nil {
				defer resp.Body.Close()
			}
			e := c.decodeError(http.MethodGet+" "+arp.PathWake(c.daemonID), resp)
			e.Err = err
			if e.StatusCode == http.StatusUnauthorized && c.onUnauth != nil {
				c.onUnauth(e)
			}
			return e
		}
		return &Error{Op: "GET " + arp.PathWake(c.daemonID), Err: err, canceled: ctx.Err() != nil}
	}
	defer func() { _ = conn.CloseNow() }()
	if conn.Subprotocol() != arp.WakeSubprotocol {
		_ = conn.Close(websocket.StatusPolicyViolation, "subprotocol "+arp.WakeSubprotocol+" required")
		return errWakeSubprotocol
	}
	wd.feed()
	conn.SetReadLimit(maxWakeMessage)
	// The daemon never sends data messages (README §9.2).
	for {
		typ, b, err := conn.Read(ctx)
		if err != nil {
			if wd.expired() {
				return errWakeDead
			}
			return err
		}
		wd.feed()
		if typ != websocket.MessageText {
			continue
		}
		var m arp.WakeMessage
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		deliver(opts, m, onReady)
	}
}
