package client

import (
	"errors"

	"github.com/dursofabio/agent-daemon/arp"
)

// PollAction is what the supervisor does with the answer of the
// cancellation poll (GET /runs/{id}/status, README §6.4).
type PollAction int

const (
	// PollContinue: keep the agent running. Also the answer to every
	// transient error (network, 5xx, 408, 429, a 404 or 401 without the ARP
	// problem code) and to a device-token 401: runs in progress continue
	// (README §4.3).
	PollContinue PollAction = iota
	// PollCancel: cancel_requested on a live run. Interrupt the agent, then
	// send cancel-ack.
	PollCancel
	// PollStop: the run is terminal (completed, failed, cancelled) or the
	// server answered 404 not_found. Stop the agent immediately and send
	// nothing: no cancel-ack, no complete.
	PollStop
)

func (a PollAction) String() string {
	switch a {
	case PollContinue:
		return "continue"
	case PollCancel:
		return "cancel"
	case PollStop:
		return "stop"
	}
	return "unknown"
}

// PollActionOf maps the result of Client.Status to the supervisor's action.
// A terminal status wins over cancel_requested.
func PollActionOf(st arp.StatusResponse, err error) PollAction {
	if err != nil {
		if IsNotFound(err) {
			return PollStop
		}
		return PollContinue
	}
	if st.Status.Terminal() {
		return PollStop
	}
	if st.CancelRequested {
		return PollCancel
	}
	return PollContinue
}

// ErrRunTerminal is matched by *RunTerminalError.
var ErrRunTerminal = errors.New("arp client: run already terminal")

// RunTerminalError is returned by CompleteRun when the final status check
// finds the run already terminal: nothing is sent, the agent is stopped
// without cancel-ack.
type RunTerminalError struct {
	RunID  string
	Status arp.RunStatus
}

func (e *RunTerminalError) Error() string {
	return "arp client: run " + e.RunID + " already terminal (" + string(e.Status) + ")"
}

// Is makes errors.Is(err, ErrRunTerminal) true.
func (e *RunTerminalError) Is(target error) bool { return target == ErrRunTerminal }
