package client

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
)

// SnapshotSenderOptions configures a SnapshotSender.
type SnapshotSenderOptions struct {
	RunID         string
	DispatchToken string
	// Interval debounces usage updates (default 250 ms, like event_flush_ms).
	Interval time.Duration
	// RequestTimeout bounds each PUT (default 30 s).
	RequestTimeout time.Duration
	// OnStop is called once, in its own goroutine, when the server rejects
	// the run for good (stale_dispatch, 404, invalid_transition).
	OnStop func(err error)
}

type usageKey struct{ provider, model string }

// SnapshotSender keeps the latest cumulative usage per (provider, model)
// and the session id of one run, and sends them with overwrite semantics
// (README §8): resending never double counts, so a failed PUT is simply
// retried on the next tick with the newest values.
//
// The session id is sent as soon as it is set, so that a crash does not
// lose the resume pointer.
type SnapshotSender struct {
	c    *Client
	opts SnapshotSenderOptions

	mu           sync.Mutex
	usage        map[usageKey]arp.Usage
	usageDirty   bool
	session      string
	sessionDirty bool
	stopped      bool
	stopErr      error

	kick    chan struct{}
	closing chan context.Context
	done    chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
}

// NewSnapshotSender starts a sender. Call Close when the run ends.
func (c *Client) NewSnapshotSender(opts SnapshotSenderOptions) *SnapshotSender {
	if opts.Interval <= 0 {
		opts.Interval = 250 * time.Millisecond
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 30 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &SnapshotSender{
		c: c, opts: opts,
		usage:   map[usageKey]arp.Usage{},
		kick:    make(chan struct{}, 1),
		closing: make(chan context.Context),
		done:    make(chan struct{}),
		ctx:     ctx, cancel: cancel,
	}
	go s.loop()
	return s
}

// SetUsage records the cumulative usage of one (provider, model). Values
// are totals since the start of the run, not deltas.
func (s *SnapshotSender) SetUsage(u arp.Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.usage[usageKey{u.Provider, u.Model}] = u
	s.usageDirty = true
}

// SetSession records the provider session id and sends it immediately.
func (s *SnapshotSender) SetSession(id string) {
	s.mu.Lock()
	if s.stopped || id == "" || id == s.session && !s.sessionDirty {
		s.mu.Unlock()
		return
	}
	s.session = id
	s.sessionDirty = true
	s.mu.Unlock()
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Err returns the error that stopped the sender, if any.
func (s *SnapshotSender) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopErr
}

// Close sends pending values once more (until ctx ends) and stops.
func (s *SnapshotSender) Close(ctx context.Context) error {
	select {
	case s.closing <- ctx:
	case <-s.done:
		return s.Err()
	case <-ctx.Done():
		s.cancel()
		<-s.done
		return s.Err()
	}
	select {
	case <-s.done:
	case <-ctx.Done():
		s.cancel()
		<-s.done
	}
	return s.Err()
}

func (s *SnapshotSender) loop() {
	defer close(s.done)
	defer s.cancel()
	t := time.NewTicker(s.opts.Interval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.send(s.ctx)
		case <-s.kick:
			s.send(s.ctx)
		case <-s.ctx.Done():
			s.mu.Lock()
			s.stopped = true
			s.mu.Unlock()
			return
		case ctx := <-s.closing:
			fctx, stop := context.WithCancel(s.ctx)
			go func() {
				select {
				case <-ctx.Done():
					stop()
				case <-fctx.Done():
				}
			}()
			s.send(fctx)
			stop()
			s.mu.Lock()
			s.stopped = true
			s.mu.Unlock()
			return
		}
	}
}

func (s *SnapshotSender) send(ctx context.Context) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	session, sendSession := s.session, s.sessionDirty
	var usage []arp.Usage
	if s.usageDirty {
		for _, u := range s.usage {
			usage = append(usage, u)
		}
		sort.Slice(usage, func(i, j int) bool {
			if usage[i].Provider != usage[j].Provider {
				return usage[i].Provider < usage[j].Provider
			}
			return usage[i].Model < usage[j].Model
		})
	}
	s.sessionDirty = false
	s.usageDirty = false
	s.mu.Unlock()

	if sendSession {
		rctx, cancel := context.WithTimeout(ctx, s.opts.RequestTimeout)
		err := s.c.PutSession(rctx, s.opts.RunID, arp.SessionRequest{DispatchToken: s.opts.DispatchToken, SessionID: session})
		cancel()
		if s.failed(err) {
			s.mu.Lock()
			s.sessionDirty = true
			s.mu.Unlock()
		}
	}
	if usage != nil {
		rctx, cancel := context.WithTimeout(ctx, s.opts.RequestTimeout)
		err := s.c.PutUsage(rctx, s.opts.RunID, arp.UsageRequest{DispatchToken: s.opts.DispatchToken, Usage: usage})
		cancel()
		if s.failed(err) {
			s.mu.Lock()
			s.usageDirty = true
			s.mu.Unlock()
		}
	}
}

// failed handles err and reports whether the value should be resent.
func (s *SnapshotSender) failed(err error) bool {
	if err == nil {
		return false
	}
	switch k := KindOf(err); {
	case k == KindStaleDispatch || k == KindNotFound || k == KindInvalidTransition:
		s.mu.Lock()
		first := !s.stopped
		s.stopped = true
		s.stopErr = err
		s.mu.Unlock()
		if first && s.opts.OnStop != nil {
			// Asynchronous, so that OnStop may call Close.
			go s.opts.OnStop(err)
		}
		return false
	case IsRetryable(err) || k == KindCanceled:
		return true
	default:
		s.c.log.Warn("snapshot rejected", "run_id", s.opts.RunID, "err", err)
		return false
	}
}
