package drivers

import (
	"sync"
	"sync/atomic"
	"time"
)

// Emitter is the lossy event fan-out shared by drivers: Send never blocks.
type Emitter struct {
	ch      chan Event
	dropped atomic.Int64
	once    sync.Once
	mu      sync.RWMutex
	closed  bool
}

// NewEmitter creates an emitter with the given buffer (default 1024).
func NewEmitter(buffer int) *Emitter {
	if buffer <= 0 {
		buffer = 1024
	}
	return &Emitter{ch: make(chan Event, buffer)}
}

// Send delivers ev if there is room, otherwise counts it as dropped.
func (e *Emitter) Send(ev Event) {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return
	}
	select {
	case e.ch <- ev:
	default:
		e.dropped.Add(1)
	}
}

// C is the read side.
func (e *Emitter) C() <-chan Event { return e.ch }

// Dropped returns how many events were lost.
func (e *Emitter) Dropped() int64 { return e.dropped.Load() }

// Close closes the channel; later Sends are ignored.
func (e *Emitter) Close() {
	e.once.Do(func() {
		e.mu.Lock()
		e.closed = true
		close(e.ch)
		e.mu.Unlock()
	})
}
