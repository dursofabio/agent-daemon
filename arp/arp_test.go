package arp

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTimeWireFormat(t *testing.T) {
	loc := time.FixedZone("x", 2*3600)
	tm := NewTime(time.Date(2026, 12, 3, 16, 4, 5, 100_000_000, loc))
	b, err := json.Marshal(tm)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(b), `"2026-12-03T14:04:05.100Z"`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	var back Time
	if err := json.Unmarshal([]byte(`"2026-12-03T16:04:05.1+02:00"`), &back); err != nil {
		t.Fatal(err)
	}
	if !back.Equal(tm.Time) {
		t.Fatalf("round trip: %v != %v", back, tm)
	}
}

func TestZeroEventTimeOmitted(t *testing.T) {
	b, _ := json.Marshal(Event{Seq: 1, Type: EventText})
	if strings.Contains(string(b), `"at"`) {
		t.Fatalf("zero at encoded: %s", b)
	}
}

func TestRequiredArraysNeverNull(t *testing.T) {
	for _, v := range []any{
		RegisterRequest{}, RegisterResponse{}, HeartbeatRequest{}, HeartbeatResponse{},
		RecoverOrphansRequest{}, RecoverOrphansResponse{}, ClaimResponse{},
		EventsRequest{}, EventsPage{}, UsageRequest{}, Workspace{},
		&ClaimResponse{}, // pointer receivers use the same method set
	} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		// EventsPage.next_after_seq is legitimately nullable.
		s := strings.ReplaceAll(string(b), `"next_after_seq":null`, "")
		if strings.Contains(s, "null") {
			t.Errorf("%T encodes null: %s", v, b)
		}
	}
}

func TestWakeDataIsObject(t *testing.T) {
	b, _ := json.Marshal(WakeMessage{Event: WakeReady})
	if got, want := string(b), `{"event":"ready","data":{}}`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestConfigDefaults(t *testing.T) {
	c := Config{ClaimPollS: 1}.WithDefaults()
	if c.ClaimPollS != 1 || c.HeartbeatIntervalS != 15 || c.Wake.KeepaliveS != 25 || c.PrepareMaxS != 600 {
		t.Fatalf("unexpected %+v", c)
	}
}

func TestPaths(t *testing.T) {
	if got := PathCancelAck("r1"); got != "/api/arp/v1/runs/r1/cancel-ack" {
		t.Fatal(got)
	}
	if got := PathWake("d1"); got != "/api/arp/v1/daemons/d1/wake" {
		t.Fatal(got)
	}
}
