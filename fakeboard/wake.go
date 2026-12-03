package fakeboard

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/dursofabio/agent-daemon/arp"
)

// wakeSub is one open wake connection. Delivery is lossy by design (README
// §9.2: no replay; the recovery claim covers lost messages).
type wakeSub struct{ ch chan arp.WakeMessage }

// Wake pushes msg to every wake connection of daemonID. Never blocks: a
// connection whose buffer is full loses the message.
func (s *Server) Wake(daemonID string, msg arp.WakeMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.wakeSubs[daemonID] {
		select {
		case sub.ch <- msg:
		default:
		}
	}
}

// WakeConnections returns the number of open wake connections of daemonID.
func (s *Server) WakeConnections(daemonID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.wakeSubs[daemonID])
}

func (s *Server) subscribe(daemonID string) *wakeSub {
	sub := &wakeSub{ch: make(chan arp.WakeMessage, 64)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wakeSubs[daemonID] == nil {
		s.wakeSubs[daemonID] = map[*wakeSub]struct{}{}
	}
	s.wakeSubs[daemonID][sub] = struct{}{}
	return sub
}

func (s *Server) unsubscribe(daemonID string, sub *wakeSub) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.wakeSubs[daemonID], sub)
}

var readyMsg = arp.WakeMessage{Event: arp.WakeReady, Data: json.RawMessage("{}")}

// handleWake serves GET /daemons/{id}/wake (README §9.1). Authentication and
// the daemon id check (403) already happened; here the transport is chosen.
func (s *Server) handleWake(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
	isWS := strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
	switch {
	case isWS && slices.Contains(s.caps, arp.CapWakeWebSocket):
		s.serveWakeWS(w, r, who.daemonID)
	case !isWS && strings.Contains(r.Header.Get("Accept"), "text/event-stream") && slices.Contains(s.caps, arp.CapWakeSSE):
		s.serveWakeSSE(w, r, who.daemonID)
	default:
		writeProblem(w, http.StatusNotFound, arp.CodeNotFound, "wake transport not supported")
	}
}

// ---- SSE ----

func sseFrame(msg arp.WakeMessage) []byte {
	data := []byte("{}")
	if len(msg.Data) > 0 && string(msg.Data) != "null" {
		var buf bytes.Buffer
		if json.Compact(&buf, msg.Data) == nil {
			data = buf.Bytes()
		}
	}
	return []byte("event: " + msg.Event + "\ndata: " + string(data) + "\n\n")
}

func (s *Server) serveWakeSSE(w http.ResponseWriter, r *http.Request, daemonID string) {
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	// Subscribe before "ready": anything published after the client has
	// read ready is guaranteed to reach it.
	sub := s.subscribe(daemonID)
	defer s.unsubscribe(daemonID, sub)

	send := func(b []byte) bool {
		if _, err := w.Write(b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if !send(sseFrame(readyMsg)) {
		return
	}
	tick := time.NewTicker(s.keepalive)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.closed:
			return
		case <-tick.C:
			if !send([]byte(": keepalive\n\n")) {
				return
			}
		case msg := <-sub.ch:
			if !send(sseFrame(msg)) {
				return
			}
		}
	}
}

// ---- WebSocket ----

func (s *Server) serveWakeWS(w http.ResponseWriter, r *http.Request, daemonID string) {
	offered := false
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(v, ",") {
			if strings.TrimSpace(p) == arp.WakeSubprotocol {
				offered = true
			}
		}
	}
	if !offered {
		writeProblem(w, http.StatusBadRequest, arp.CodeInvalidRequest, "subprotocol "+arp.WakeSubprotocol+" required")
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:    []string{arp.WakeSubprotocol},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Read loop: discards client data messages (README §9.2) and lets Ping
	// receive pongs. CloseRead would close the connection on data instead.
	go func() {
		defer cancel()
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	}()

	sub := s.subscribe(daemonID)
	defer s.unsubscribe(daemonID, sub)

	write := func(msg arp.WakeMessage) bool {
		b, err := json.Marshal(msg)
		if err != nil {
			return false
		}
		wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
		defer wcancel()
		return c.Write(wctx, websocket.MessageText, b) == nil
	}
	if !write(readyMsg) {
		return
	}

	// Ping every keepalive in its own goroutine: Ping blocks until the pong.
	go func() {
		tick := time.NewTicker(s.keepalive)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				pctx, pcancel := context.WithTimeout(ctx, 2*s.keepalive)
				err := c.Ping(pctx)
				pcancel()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.closed:
			_ = c.Close(websocket.StatusGoingAway, "server closing")
			return
		case msg := <-sub.ch:
			if !write(msg) {
				return
			}
		}
	}
}
