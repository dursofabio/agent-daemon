package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
)

// Error is returned by every Client method when the request did not succeed:
// a non-2xx response, a network failure, or an undecodable 2xx body.
//
// When the server sent an application/problem+json body, Problem holds it and
// errors.As(err, new(*arp.Problem)) works. Bodies that are not a problem
// document (an HTML 502 from a proxy, an empty 503) leave Problem nil; the
// classification then relies on StatusCode alone.
type Error struct {
	// Op is "METHOD /path".
	Op string
	// StatusCode is the HTTP status, 0 for network errors.
	StatusCode int
	// Problem is the decoded problem document, if any.
	Problem *arp.Problem
	// RetryAfter is the parsed Retry-After header (429/503), 0 if absent.
	RetryAfter time.Duration
	// Body is a short excerpt of a non-problem error body, for logs.
	Body string
	// Err is the underlying network or decoding error, if any.
	Err error

	// canceled is set when the caller's context ended during the request.
	canceled bool
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("arp client: ")
	b.WriteString(e.Op)
	switch {
	case e.Problem != nil:
		b.WriteString(": ")
		b.WriteString(e.Problem.Error())
	case e.StatusCode != 0:
		fmt.Fprintf(&b, ": HTTP %d", e.StatusCode)
		if e.Body != "" {
			fmt.Fprintf(&b, ": %q", e.Body)
		}
	}
	if e.Err != nil {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	return b.String()
}

// Unwrap exposes both the problem document and the underlying error.
func (e *Error) Unwrap() []error {
	var errs []error
	if e.Problem != nil {
		errs = append(errs, e.Problem)
	}
	if e.Err != nil {
		errs = append(errs, e.Err)
	}
	return errs
}

// Code returns the problem code, or "" when there is no problem document.
func (e *Error) Code() arp.ErrorCode {
	if e.Problem == nil {
		return ""
	}
	return e.Problem.Code
}

// Kind classifies an error according to README §3.
type Kind int

const (
	// KindNone: err is nil.
	KindNone Kind = iota
	// KindOther: not an ARP response (e.g. a local encoding error).
	KindOther
	// KindCanceled: the caller's context ended. Not transient.
	KindCanceled
	// KindTransient: 5xx, 408, network errors, undecodable 2xx bodies, and
	// a 404 or 401 without the matching problem code (a proxy, a misrouted
	// request or a deploy window, not an answer of the ARP server). Retry
	// with backoff (§11).
	KindTransient
	// KindRateLimited: 429. Retry honoring Retry-After.
	KindRateLimited
	// KindInvalidRequest: 400. Do not retry; log.
	KindInvalidRequest
	// KindUnauthorized: 401 with code token_invalid or token_expired.
	// Device token: ask for a new login and stop claiming. Run token: stop
	// the agent.
	KindUnauthorized
	// KindForbidden: 403. runtime_not_owned: drop the runtime, re-register.
	// forbidden (the token does not authorize the resource, e.g. another
	// daemon's id): do not retry, log. Check Error.Code to tell them apart.
	KindForbidden
	// KindNotFound: 404 with code not_found. Run: stop the agent
	// immediately, without cancel-ack (§6.4). Daemon: re-register. Only
	// this kind may trigger such destructive actions.
	KindNotFound
	// KindStaleDispatch: 409 stale_dispatch. Discard the work silently.
	KindStaleDispatch
	// KindInvalidTransition: any other 409. Do not retry.
	KindInvalidTransition
	// KindCapabilityRequired: 422. Log; updating is up to the operator.
	KindCapabilityRequired
	// KindRejected: any other 4xx. Do not retry.
	KindRejected
)

var kindNames = [...]string{"none", "other", "canceled", "transient", "rate_limited", "invalid_request",
	"unauthorized", "forbidden", "not_found", "stale_dispatch", "invalid_transition", "capability_required", "rejected"}

func (k Kind) String() string {
	if int(k) < len(kindNames) {
		return kindNames[k]
	}
	return "kind(" + strconv.Itoa(int(k)) + ")"
}

// KindOf classifies err.
func KindOf(err error) Kind {
	if err == nil {
		return KindNone
	}
	var e *Error
	if !errors.As(err, &e) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return KindCanceled
		}
		return KindOther
	}
	if e.canceled {
		return KindCanceled
	}
	return kindOfStatus(e.StatusCode, e.Code())
}

func kindOfStatus(status int, code arp.ErrorCode) Kind {
	switch {
	case status == 0:
		return KindTransient
	case status >= 200 && status < 300:
		return KindTransient // undecodable success body; every ARP call is idempotent
	case status == http.StatusBadRequest:
		return KindInvalidRequest
	case status == http.StatusUnauthorized:
		if code == arp.CodeTokenInvalid || code == arp.CodeTokenExpired {
			return KindUnauthorized
		}
		return KindTransient // not an ARP answer: do not log out
	case status == http.StatusForbidden:
		return KindForbidden
	case status == http.StatusNotFound:
		if code == arp.CodeNotFound {
			return KindNotFound
		}
		return KindTransient // not an ARP answer: never stop an agent on it
	case status == http.StatusRequestTimeout:
		return KindTransient
	case status == http.StatusConflict:
		if code == arp.CodeStaleDispatch {
			return KindStaleDispatch
		}
		return KindInvalidTransition
	case status == http.StatusUnprocessableEntity:
		return KindCapabilityRequired
	case status == http.StatusTooManyRequests:
		return KindRateLimited
	case status >= 500:
		return KindTransient
	case status >= 400:
		return KindRejected
	default:
		return KindTransient // 1xx/3xx that escaped the transport
	}
}

// IsRetryable reports whether err should be retried with backoff
// (5xx, 408, 429, network errors, 404/401 without an ARP problem code).
func IsRetryable(err error) bool {
	k := KindOf(err)
	return k == KindTransient || k == KindRateLimited
}

// IsStaleDispatch reports a 409 stale_dispatch: the caller lost the
// assignment and MUST discard its work without reporting it (README §1.3).
func IsStaleDispatch(err error) bool { return KindOf(err) == KindStaleDispatch }

// IsUnauthorized reports a 401 token_invalid/token_expired: the device token
// needs a new login. A bare 401 (no problem code) is transient instead.
func IsUnauthorized(err error) bool { return KindOf(err) == KindUnauthorized }

// IsNotFound reports a 404 not_found: for a run, stop the agent
// immediately; for the daemon, re-register. A 404 without that problem code
// is transient and MUST NOT trigger either.
func IsNotFound(err error) bool { return KindOf(err) == KindNotFound }

// IsPermanent reports a 4xx answer of the ARP server that will not change
// on retry (README §11 "rifiuti permanenti"): everything but 408, 429 and
// the 404/401 responses that are classified as transient.
func IsPermanent(err error) bool {
	var e *Error
	if !errors.As(err, &e) || IsRetryable(err) {
		return false
	}
	s := e.StatusCode
	return s >= 400 && s < 500
}

// ErrTransient is matched (errors.Is) by every *Error whose Kind is
// transient or rate limited, i.e. worth retrying. Callers outside this
// package that must not import it can test for the Transient method
// instead: interface{ Transient() bool }.
var ErrTransient = errors.New("arp client: transient error")

// Transient reports whether the error is worth retrying (KindTransient or
// KindRateLimited).
func (e *Error) Transient() bool {
	k := KindOf(e)
	return k == KindTransient || k == KindRateLimited
}

// Is makes errors.Is(err, ErrTransient) true for transient errors.
func (e *Error) Is(target error) bool { return target == ErrTransient && e.Transient() }

// RetryAfter returns the server-requested delay carried by err, if any.
func RetryAfter(err error) (time.Duration, bool) {
	var e *Error
	if errors.As(err, &e) && e.RetryAfter > 0 {
		return e.RetryAfter, true
	}
	return 0, false
}

// parseRetryAfter accepts delta-seconds or an HTTP-date (RFC 9110 §10.2.3).
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n <= 0 {
			return 0
		}
		const maxRetryAfter = 24 * time.Hour
		if n > int64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}
