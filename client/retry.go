package client

import (
	"context"
	"math/rand/v2"
	"time"
)

// Backoff describes an exponential backoff with symmetric jitter.
// The delay before retry n (0-based) is Initial × Multiplier^n, capped at
// Max, then multiplied by a random factor in [1-Jitter, 1+Jitter].
type Backoff struct {
	Initial    time.Duration
	Max        time.Duration
	Multiplier float64 // default 2
	Jitter     float64 // default 0.2 (±20%); negative disables jitter
	// Attempts is the total number of calls Retry makes; 0 means "until
	// the context ends".
	Attempts int

	// Rand returns a number in [0, 1). Default: math/rand/v2.
	Rand func() float64
	// After is time.After by default; tests replace it to avoid sleeping.
	After func(time.Duration) <-chan time.Time
}

// Delay returns the jittered delay before retry n (0-based).
func (b Backoff) Delay(n int) time.Duration {
	mult := b.Multiplier
	if mult <= 0 {
		mult = 2
	}
	d := float64(b.Initial)
	for i := 0; i < n; i++ {
		d *= mult
		if b.Max > 0 && d >= float64(b.Max) {
			break
		}
	}
	if b.Max > 0 && d > float64(b.Max) {
		d = float64(b.Max)
	}
	j := b.Jitter
	if j == 0 {
		j = 0.2
	}
	if j > 0 {
		r := rand.Float64
		if b.Rand != nil {
			r = b.Rand
		}
		d *= 1 + j*(2*r()-1)
	}
	return time.Duration(d)
}

func (b Backoff) after(d time.Duration) <-chan time.Time {
	if b.After != nil {
		return b.After(d)
	}
	return time.After(d)
}

// sleep waits d or until ctx ends.
func (b Backoff) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.after(d):
		return nil
	}
}

// Retry calls fn until it succeeds, returns a non-retryable error (see
// IsRetryable), the attempts are exhausted or ctx ends. Between attempts it
// waits b.Delay(n), or the server's Retry-After when that is longer.
// It returns the last error of fn; if ctx ends while waiting, that last
// error is returned (callers check ctx.Err() themselves).
func Retry(ctx context.Context, b Backoff, fn func(context.Context) error) error {
	for n := 0; ; n++ {
		err := fn(ctx)
		if err == nil || !IsRetryable(err) {
			return err
		}
		if b.Attempts > 0 && n+1 >= b.Attempts {
			return err
		}
		d := b.Delay(n)
		if ra, ok := RetryAfter(err); ok && ra > d {
			d = ra
		}
		if serr := b.sleep(ctx, d); serr != nil {
			return err
		}
	}
}
