package assets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// flakyFetcher fails with errs[i] on call i, then serves blob.
type flakyFetcher struct {
	blob  []byte
	errs  []error
	calls atomic.Int32
	onTry func(n int)
}

func (f *flakyFetcher) Fetch(_ context.Context, _ string) (io.ReadCloser, error) {
	n := int(f.calls.Add(1))
	if f.onTry != nil {
		f.onTry(n)
	}
	if n <= len(f.errs) && f.errs[n-1] != nil {
		return nil, f.errs[n-1]
	}
	return io.NopCloser(bytes.NewReader(f.blob)), nil
}

// timeoutErr is a client-side timeout that also wraps DeadlineExceeded, as
// net/http does.
type timeoutErr struct{}

func (timeoutErr) Error() string {
	return "Get skill: context deadline exceeded (Client.Timeout exceeded)"
}
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }
func (timeoutErr) Unwrap() error   { return context.DeadlineExceeded }

var _ net.Error = timeoutErr{}

func noWait(int) time.Duration { return 0 }

func newRetryCache(t *testing.T, f Fetcher) *Cache {
	t.Helper()
	c, err := NewCache(t.TempDir(), f, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	c.SetRetry(Retry{Backoff: noWait})
	return c
}

func TestIsTransient(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("%w: HTTP 503", ErrTransient), true},
		{timeoutErr{}, true},
		{&net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{&net.DNSError{Err: "no such host", Name: "x"}, true},
		{fmt.Errorf("read body: %w", io.ErrUnexpectedEOF), true},
		{errors.New("HTTP 404"), false},
		{fmt.Errorf("%w: x", ErrDigestMismatch), false},
		{nil, false},
	} {
		if got := IsTransient(tc.err); got != tc.want {
			t.Errorf("IsTransient(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestArchiveRetriesTransientFailures(t *testing.T) {
	good := tgz(t, entry{name: "SKILL.md", body: "x"})
	d := digest(good)
	f := &flakyFetcher{blob: good, errs: []error{fmt.Errorf("%w: HTTP 502", ErrTransient), timeoutErr{}}}
	p, err := newRetryCache(t, f).Archive(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); !bytes.Equal(b, good) || f.calls.Load() != 3 {
		t.Fatalf("calls %d", f.calls.Load())
	}
}

func TestArchiveUnavailableAfterRetries(t *testing.T) {
	good := tgz(t, entry{name: "SKILL.md", body: "x"})
	d := digest(good)
	f := &flakyFetcher{blob: good, errs: []error{timeoutErr{}, timeoutErr{}, timeoutErr{}}}
	_, err := newRetryCache(t, f).Archive(context.Background(), d)
	var ue *UnavailableError
	if !errors.As(err, &ue) || !errors.Is(err, ErrUnavailable) || ue.Attempts != 3 || f.calls.Load() != 3 {
		t.Fatalf("err %v, calls %d", err, f.calls.Load())
	}
	// A client timeout inside must not look like the caller's cancellation.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("unavailable error exposes a context error: %v", err)
	}
}

func TestArchivePermanentFailuresAreNotRetried(t *testing.T) {
	good := tgz(t, entry{name: "SKILL.md", body: "x"})
	d := digest(good)
	notFound := &flakyFetcher{blob: good, errs: []error{errors.New("HTTP 404")}}
	if _, err := newRetryCache(t, notFound).Archive(context.Background(), d); err == nil || errors.Is(err, ErrUnavailable) || notFound.calls.Load() != 1 {
		t.Fatalf("404: err %v, calls %d", err, notFound.calls.Load())
	}
	evil := &flakyFetcher{blob: tgz(t, entry{name: "SKILL.md", body: "evil"})}
	if _, err := newRetryCache(t, evil).Archive(context.Background(), d); !errors.Is(err, ErrDigestMismatch) || evil.calls.Load() != 1 {
		t.Fatalf("mismatch: err %v, calls %d", err, evil.calls.Load())
	}
}

func TestArchiveRetryStopsOnCancel(t *testing.T) {
	good := tgz(t, entry{name: "SKILL.md", body: "x"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &flakyFetcher{blob: good, errs: []error{ErrTransient, ErrTransient, ErrTransient}}
	f.onTry = func(int) { cancel() }
	_, err := newRetryCache(t, f).Archive(ctx, digest(good))
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) || f.calls.Load() != 1 {
		t.Fatalf("err %v, calls %d", err, f.calls.Load())
	}
	// Cancelled during the backoff wait.
	ctx2, cancel2 := context.WithCancel(context.Background())
	f2 := &flakyFetcher{blob: good, errs: []error{ErrTransient, ErrTransient}}
	c := newRetryCache(t, f2)
	c.SetRetry(Retry{Backoff: func(int) time.Duration { cancel2(); return time.Hour }})
	if _, err := c.Archive(ctx2, digest(good)); !errors.Is(err, context.Canceled) || f2.calls.Load() != 1 {
		t.Fatalf("err %v, calls %d", err, f2.calls.Load())
	}
}

func TestDefaultBackoffIsShortWithJitter(t *testing.T) {
	for n := 1; n <= 3; n++ {
		base := 300 * time.Millisecond << (n - 1)
		for range 50 {
			if d := DefaultBackoff(n); d < base/2 || d >= base*3/2 {
				t.Fatalf("attempt %d: %v outside [%v, %v)", n, d, base/2, base*3/2)
			}
		}
	}
}

type selfTransient struct{ transient bool }

func (e selfTransient) Error() string   { return "self-classified" }
func (e selfTransient) Transient() bool { return e.transient }

func TestIsTransientSelfClassified(t *testing.T) {
	if !IsTransient(fmt.Errorf("fetch: %w", selfTransient{true})) {
		t.Fatal("an error reporting Transient() == true must be transient")
	}
	if IsTransient(selfTransient{false}) {
		t.Fatal("an error reporting Transient() == false must not be transient")
	}
}
