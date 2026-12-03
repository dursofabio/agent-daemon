package client

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/redact"
)

// maxJSONFieldBytes caps input, request and raw. README §8 limits only
// content and output; an uncapped tool input could exceed the 1 MiB batch
// limit on its own, so a larger value is replaced by truncatedJSON.
const maxJSONFieldBytes = arp.MaxEventFieldBytes

// truncatedJSON replaces a JSON field (input, request, raw) that exceeds
// maxJSONFieldBytes after redaction.
var truncatedJSON = json.RawMessage(`{"_truncated":true}`)

// EventBatcherOptions configures an EventBatcher.
type EventBatcherOptions struct {
	RunID         string
	DispatchToken string

	// FlushInterval is event_flush_ms (default 250 ms).
	FlushInterval time.Duration
	// MaxEvents and MaxBytes bound one batch (defaults and upper bounds:
	// 500 events, 1 MiB).
	MaxEvents int
	MaxBytes  int
	// MaxQueued bounds the events waiting to be sent while the server is
	// unreachable; beyond it the oldest are dropped (gaps in seq are
	// tolerated by the server). Default 10000.
	MaxQueued int
	// MaxAttempts is the number of sends of one batch before it is dropped
	// (default 3).
	MaxAttempts int
	// RequestTimeout bounds each POST (default 30 s).
	RequestTimeout time.Duration
	// AllowRaw keeps Event.Raw. Set it only if the server announced
	// events.raw (README §8); otherwise raw is dropped.
	AllowRaw bool

	// OnStop is called once, in its own goroutine, when the server
	// ends the run's event stream: 409 stale_dispatch (discard the run
	// silently), 404 (run unknown: stop the agent) or another 409 (the run
	// is terminal and late_event_grace_s has passed).
	OnStop func(err error)
}

// EventBatcher sends the events of one run (README §8).
//
//   - Add assigns seq (from 1, strictly increasing) and stamps at with the
//     observation time when the event has none.
//   - Adjacent text (or thinking) deltas of the same parent are merged
//     before getting a seq, up to 64 KiB.
//   - The first event of the run is sent immediately, then batches leave
//     every FlushInterval or as soon as MaxEvents are queued.
//   - Before sending, tool input/output, permission requests, messages,
//     error details and text are redacted (package redact), then content and output are cut
//     to 64 KiB on a UTF-8 boundary with output_truncated set.
//   - A batch that keeps failing is dropped: lost batches leave gaps in seq,
//     which the server tolerates. Resending is safe (dedup on (run, seq)).
//   - 409 stale_dispatch, 404 or invalid_transition stop the batcher; later
//     Adds are ignored.
//
// Events is lossy by design: it never blocks the caller and never decides
// the outcome of a run.
type EventBatcher struct {
	c    *Client
	opts EventBatcherOptions

	mu        sync.Mutex
	queue     []*queued
	nextSeq   int64
	sentAny   bool
	stopped   bool
	stopErr   error
	notBefore time.Time
	dropped   int

	kick    chan struct{}
	closing chan context.Context
	done    chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
}

type queued struct {
	ev arp.Event
	// sealed events were already prepared (and possibly sent): they are no
	// longer merged and keep their encoded size.
	sealed   bool
	size     int
	attempts int
}

// NewEventBatcher starts a batcher for one run. Call Close when the run ends.
func (c *Client) NewEventBatcher(opts EventBatcherOptions) *EventBatcher {
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = 250 * time.Millisecond
	}
	if opts.MaxEvents <= 0 || opts.MaxEvents > arp.MaxEventsPerBatch {
		opts.MaxEvents = arp.MaxEventsPerBatch
	}
	if opts.MaxBytes <= 0 || opts.MaxBytes > arp.MaxEventBatchBytes {
		opts.MaxBytes = arp.MaxEventBatchBytes
	}
	if opts.MaxQueued <= 0 {
		opts.MaxQueued = 10000
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = 3
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 30 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &EventBatcher{
		c:       c,
		opts:    opts,
		nextSeq: 1,
		kick:    make(chan struct{}, 1),
		closing: make(chan context.Context),
		done:    make(chan struct{}),
		ctx:     ctx,
		cancel:  cancel,
	}
	go b.loop()
	return b
}

// Add queues ev and returns its seq. It returns false if the batcher has
// stopped or is closed. The caller's Seq is ignored.
func (b *EventBatcher) Add(ev arp.Event) (int64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return 0, false
	}
	if ev.At.IsZero() {
		ev.At = arp.NewTime(b.c.now())
	}
	if n := len(b.queue); n > 0 && mergeable(b.queue[n-1], ev) {
		last := b.queue[n-1]
		last.ev.Content += ev.Content
		return last.ev.Seq, true
	}
	ev.Seq = b.nextSeq
	b.nextSeq++
	b.queue = append(b.queue, &queued{ev: ev})
	if len(b.queue) > b.opts.MaxQueued {
		b.queue = b.queue[1:]
		b.dropped++
	}
	if !b.sentAny || len(b.queue) >= b.opts.MaxEvents {
		b.sentAny = true
		select {
		case b.kick <- struct{}{}:
		default:
		}
	}
	return ev.Seq, true
}

func mergeable(last *queued, ev arp.Event) bool {
	if last.sealed || last.ev.Type != ev.Type || (ev.Type != arp.EventText && ev.Type != arp.EventThinking) {
		return false
	}
	if !samePtr(last.ev.ParentCallID, ev.ParentCallID) {
		return false
	}
	return len(last.ev.Content)+len(ev.Content) <= arp.MaxEventFieldBytes
}

func samePtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Dropped returns how many events were dropped (queue overflow, failed
// batches, oversize events).
func (b *EventBatcher) Dropped() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dropped
}

// Err returns the error that stopped the batcher, if any.
func (b *EventBatcher) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopErr
}

// Close sends what is queued (until ctx ends) and stops the batcher. It is
// safe to call more than once.
func (b *EventBatcher) Close(ctx context.Context) error {
	select {
	case b.closing <- ctx:
	case <-b.done:
		return b.Err()
	case <-ctx.Done():
		b.cancel()
		<-b.done
		return b.Err()
	}
	select {
	case <-b.done:
	case <-ctx.Done():
		b.cancel()
		<-b.done
	}
	return b.Err()
}

func (b *EventBatcher) loop() {
	defer close(b.done)
	defer b.cancel()
	t := time.NewTicker(b.opts.FlushInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			b.flush(b.ctx, false)
		case <-b.kick:
			b.flush(b.ctx, false)
		case <-b.ctx.Done():
			b.mu.Lock()
			b.stopped = true
			b.mu.Unlock()
			return
		case ctx := <-b.closing:
			b.mu.Lock()
			b.notBefore = time.Time{}
			b.mu.Unlock()
			// Bind the final flush to the caller's deadline as well.
			fctx, stop := context.WithCancel(b.ctx)
			go func() {
				select {
				case <-ctx.Done():
					stop()
				case <-fctx.Done():
				}
			}()
			b.flush(fctx, true)
			stop()
			b.mu.Lock()
			b.stopped = true
			b.queue = nil
			b.mu.Unlock()
			return
		}
	}
}

// flush sends batches until the queue is empty. When final is false it
// returns at the first failed send (the next tick retries); when final is
// true it keeps retrying until the queue is empty or ctx ends.
func (b *EventBatcher) flush(ctx context.Context, final bool) {
	for ctx.Err() == nil {
		batch, ok := b.take()
		if !ok {
			return
		}
		rctx, cancel := context.WithTimeout(ctx, b.opts.RequestTimeout)
		events := make([]arp.Event, len(batch))
		for i, q := range batch {
			events[i] = q.ev
		}
		_, err := b.c.AppendEvents(rctx, b.opts.RunID, arp.EventsRequest{DispatchToken: b.opts.DispatchToken, Events: events})
		cancel()
		if !b.handle(batch, err) {
			if !final {
				return
			}
			// Final flush: retry after a short pause until ctx ends.
			b.mu.Lock()
			wait := b.notBefore.Sub(b.c.now())
			b.mu.Unlock()
			if wait < b.opts.FlushInterval {
				wait = b.opts.FlushInterval
			}
			select {
			case <-ctx.Done():
				return
			case <-b.c.after(wait):
			}
		}
	}
}

// take removes and returns the next batch, preparing (redacting,
// truncating, measuring) events the first time they are taken.
func (b *EventBatcher) take() ([]*queued, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped || len(b.queue) == 0 || b.c.now().Before(b.notBefore) {
		return nil, false
	}
	overhead := len(`{"dispatch_token":,"events":[]}`) + len(strconv.Quote(b.opts.DispatchToken)) + 16
	budget := b.opts.MaxBytes - overhead
	var batch []*queued
	size := 0
	i := 0
	for ; i < len(b.queue) && len(batch) < b.opts.MaxEvents; i++ {
		q := b.queue[i]
		if !q.sealed {
			q.ev = prepareEvent(q.ev, b.opts.AllowRaw)
			enc, err := json.Marshal(q.ev)
			q.sealed = true
			if err != nil {
				q.size = -1
			} else {
				q.size = len(enc) + 1 // comma
			}
		}
		if q.size < 0 || q.size > budget {
			// Cannot ever fit: drop it, leaving a gap in seq.
			b.dropped++
			b.c.log.Warn("events: dropping oversize event", "run_id", b.opts.RunID, "seq", q.ev.Seq, "bytes", q.size)
			b.queue[i] = nil
			continue
		}
		if size+q.size > budget {
			break
		}
		size += q.size
		batch = append(batch, q)
	}
	b.queue = b.queue[i:]
	return batch, len(batch) > 0
}

// handle processes the outcome of a send. It returns true if the caller may
// continue with the next batch.
func (b *EventBatcher) handle(batch []*queued, err error) bool {
	if err == nil {
		return true
	}
	k := KindOf(err)
	b.mu.Lock()
	switch {
	case k == KindStaleDispatch || k == KindNotFound || k == KindInvalidTransition:
		first := !b.stopped
		b.stopped = true
		b.stopErr = err
		b.queue = nil
		b.mu.Unlock()
		if k != KindStaleDispatch {
			b.c.log.Info("events: run no longer accepts events", "run_id", b.opts.RunID, "err", err)
		}
		if first && b.opts.OnStop != nil {
			// Asynchronous, so that OnStop may call Close.
			go b.opts.OnStop(err)
		}
		return false
	case IsRetryable(err) || k == KindCanceled:
		var keep []*queued
		for _, q := range batch {
			q.attempts++
			if q.attempts < b.opts.MaxAttempts {
				keep = append(keep, q)
			} else {
				b.dropped++
			}
		}
		b.queue = append(keep, b.queue...)
		if ra, ok := RetryAfter(err); ok {
			b.notBefore = b.c.now().Add(ra)
		}
		b.mu.Unlock()
		b.c.log.Debug("events: batch failed, will retry", "run_id", b.opts.RunID, "err", err)
		return false
	default:
		// 400, 401, 403, 422…: this batch will never be accepted as is.
		b.dropped += len(batch)
		b.mu.Unlock()
		b.c.log.Warn("events: batch rejected", "run_id", b.opts.RunID, "err", err)
		return true
	}
}

// redactWindow bounds the text redacted per field. Redaction runs before
// the 64 KiB cut (cutting first could split a secret so that it no longer
// matches), but on at most twice the limit, so huge tool outputs do not
// cost unbounded regexp time; a secret straddling the final cut is still
// seen whole.
const redactWindow = 2 * arp.MaxEventFieldBytes

// prepareEvent applies redaction and the size limits of README §8.
func prepareEvent(ev arp.Event, allowRaw bool) arp.Event {
	var cut bool
	ev.Content, cut = redactField(ev.Content)
	ev.OutputTruncated = ev.OutputTruncated || cut
	ev.Output, cut = redactField(ev.Output)
	ev.OutputTruncated = ev.OutputTruncated || cut
	ev.Message, _ = redactField(ev.Message)
	ev.Detail, _ = redactField(ev.Detail)
	ev.Input = redactJSON(ev.Input)
	ev.Request = redactJSON(ev.Request)
	if allowRaw {
		ev.Raw = redactJSON(ev.Raw)
	} else {
		ev.Raw = nil
	}
	return ev
}

// redactField redacts s and cuts it to MaxEventFieldBytes on a UTF-8
// boundary, reporting whether it was cut. Invalid UTF-8 (binary tool
// output) is replaced with U+FFFD first: JSON encoding would do it anyway,
// growing each bad byte to three after the cut, and the server measures the
// 64 KiB limit on the decoded string (README §3, §8).
func redactField(s string) (string, bool) {
	if s == "" {
		return s, false
	}
	s = redact.String(strings.ToValidUTF8(truncateUTF8(s, redactWindow), "\uFFFD"))
	if len(s) > arp.MaxEventFieldBytes {
		return truncateUTF8(s, arp.MaxEventFieldBytes), true
	}
	return s, false
}

func redactJSON(v json.RawMessage) json.RawMessage {
	if len(v) == 0 {
		return v
	}
	if len(v) > redactWindow {
		return truncatedJSON
	}
	return capJSON(redact.JSON(v))
}

func capJSON(v json.RawMessage) json.RawMessage {
	if len(v) > maxJSONFieldBytes {
		return truncatedJSON
	}
	return v
}
