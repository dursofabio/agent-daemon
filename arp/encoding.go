package arp

import (
	"encoding/json"
	"time"
)

// TimeLayout is the wire format of every ARP date: RFC 3339 with
// milliseconds, in UTC (README §3).
const TimeLayout = "2006-01-02T15:04:05.000Z07:00"

// Time is a time.Time that encodes as TimeLayout and decodes any RFC 3339
// value. The zero value is omitted by fields tagged omitzero.
type Time struct{ time.Time }

// NewTime wraps t.
func NewTime(t time.Time) Time { return Time{t} }

func (t Time) MarshalJSON() ([]byte, error) {
	return json.Marshal(t.UTC().Format(TimeLayout))
}

func (t *Time) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		t.Time = time.Time{}
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return err
	}
	t.Time = v
	return nil
}

// Required arrays must encode as [] and never as null; wake payloads must be
// a JSON object. The MarshalJSON methods below normalize nil values so that
// neither side has to remember.

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (r RegisterRequest) MarshalJSON() ([]byte, error) {
	type plain RegisterRequest
	r.Runtimes = nonNil(r.Runtimes)
	return json.Marshal(plain(r))
}

func (r RegisterResponse) MarshalJSON() ([]byte, error) {
	type plain RegisterResponse
	r.Runtimes = nonNil(r.Runtimes)
	r.ServerCapabilities = nonNil(r.ServerCapabilities)
	return json.Marshal(plain(r))
}

func (r HeartbeatRequest) MarshalJSON() ([]byte, error) {
	type plain HeartbeatRequest
	r.Runtimes = nonNil(r.Runtimes)
	r.ActiveRunIDs = nonNil(r.ActiveRunIDs)
	return json.Marshal(plain(r))
}

func (r HeartbeatResponse) MarshalJSON() ([]byte, error) {
	type plain HeartbeatResponse
	r.ServerCapabilities = nonNil(r.ServerCapabilities)
	r.Commands = nonNil(r.Commands)
	return json.Marshal(plain(r))
}

func (r RecoverOrphansRequest) MarshalJSON() ([]byte, error) {
	type plain RecoverOrphansRequest
	r.PendingTerminalRunIDs = nonNil(r.PendingTerminalRunIDs)
	return json.Marshal(plain(r))
}

func (r RecoverOrphansResponse) MarshalJSON() ([]byte, error) {
	type plain RecoverOrphansResponse
	r.RecoveredRunIDs = nonNil(r.RecoveredRunIDs)
	return json.Marshal(plain(r))
}

func (r ClaimResponse) MarshalJSON() ([]byte, error) {
	type plain ClaimResponse
	r.Runs = nonNil(r.Runs)
	return json.Marshal(plain(r))
}

func (r EventsRequest) MarshalJSON() ([]byte, error) {
	type plain EventsRequest
	r.Events = nonNil(r.Events)
	return json.Marshal(plain(r))
}

func (r EventsPage) MarshalJSON() ([]byte, error) {
	type plain EventsPage
	r.Events = nonNil(r.Events)
	return json.Marshal(plain(r))
}

func (r UsageRequest) MarshalJSON() ([]byte, error) {
	type plain UsageRequest
	r.Usage = nonNil(r.Usage)
	return json.Marshal(plain(r))
}

func (w Workspace) MarshalJSON() ([]byte, error) {
	type plain Workspace
	w.Repos = nonNil(w.Repos)
	return json.Marshal(plain(w))
}

func (m WakeMessage) MarshalJSON() ([]byte, error) {
	type plain WakeMessage
	if len(m.Data) == 0 || string(m.Data) == "null" {
		m.Data = json.RawMessage("{}")
	}
	return json.Marshal(plain(m))
}
