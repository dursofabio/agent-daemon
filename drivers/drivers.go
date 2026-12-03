// Package drivers defines the vendor-neutral contract for driving coding-agent
// CLIs (Claude Code, Codex, opencode, ...). Each provider lives in its own
// sub-package and registers itself with Register.
//
// Two channels, two guarantees:
//   - Session.Events() is lossy: it is for UIs and logs and drops events when
//     nobody reads fast enough.
//   - Session.Wait() is the only source of truth about the outcome and never
//     depends on anyone reading Events().
package drivers

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"
)

// EventKind is the normalized event type, shared by every provider.
type EventKind string

const (
	EventText       EventKind = "text.delta"
	EventThinking   EventKind = "thinking.delta"
	EventToolStart  EventKind = "tool.start"
	EventToolEnd    EventKind = "tool.end"
	EventSession    EventKind = "session"    // session id known: emitted as early as possible
	EventUsage      EventKind = "usage"      // per-run totals so far
	EventPermission EventKind = "permission" // a permission request and the decision taken
	EventLog        EventKind = "log"
	EventTurnEnd    EventKind = "turn.end"
)

// Event is a flat union: only the fields relevant to Kind are set.
type Event struct {
	Kind      EventKind       `json:"kind"`
	Time      time.Time       `json:"time"`
	Text      string          `json:"text,omitempty"`
	CallID    string          `json:"call_id,omitempty"` // rewritten per run, see lesson 15
	Tool      string          `json:"tool,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	Output    string          `json:"output,omitempty"`
	Status    string          `json:"status,omitempty"` // tool.end: ok | error | denied; permission: allow | deny
	ParentID  string          `json:"parent_id,omitempty"`
	SessionID string          `json:"session_id,omitempty"`
	Usage     Usage           `json:"usage,omitempty"`
	Level     string          `json:"level,omitempty"`
	Raw       json.RawMessage `json:"raw,omitempty"`
}

// TokenUsage uses exclusive buckets: no bucket includes another.
type TokenUsage struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
}

// Usage is keyed by model id. Always per run, never cumulative over a session.
type Usage map[string]TokenUsage

// Status is the final state of a session.
type Status string

const (
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
	StatusTimeout   Status = "timeout"
)

// FailureReason uses the ARP v1 failure_reason vocabulary (protocol-spec §5),
// so the daemon can forward it unchanged.
type FailureReason string

const (
	FailureNone            FailureReason = ""
	FailureAgentError      FailureReason = "agent_error"
	FailureAgentTimeout    FailureReason = "agent_timeout"
	FailureContextOverflow FailureReason = "context_overflow"
	FailureRefused         FailureReason = "refused"
	FailureResumeRejected  FailureReason = "resume_rejected"
	FailureProviderNetwork FailureReason = "provider_network"
	FailureCancelled       FailureReason = "cancelled_by_user"
)

// ResumeOutcome says what happened to a requested resume.
type ResumeOutcome string

const (
	ResumeNotRequested ResumeOutcome = "not_requested"
	ResumeAccepted     ResumeOutcome = "accepted"
	ResumeRejected     ResumeOutcome = "rejected"
	ResumeUnknown      ResumeOutcome = "unknown"
)

// Result is authoritative. Output is only the final answer and stays empty
// when the run did not complete: never placeholder text.
type Result struct {
	Status           Status        `json:"status"`
	FailureReason    FailureReason `json:"failure_reason,omitempty"`
	Error            string        `json:"error,omitempty"`
	Output           string        `json:"output"`
	SessionID        string        `json:"session_id,omitempty"`
	SessionPoisoned  bool          `json:"session_poisoned"`
	Resume           ResumeOutcome `json:"resume"`
	Usage            Usage         `json:"usage,omitempty"`
	ToolCallsStarted int           `json:"tool_calls_started"`
	// ProviderNetworkError: the run ended on an error of the provider API or
	// the network (overload, 5xx, connection, timeout). FailureReason is
	// FailureProviderNetwork (retryable) only when no tool call had started;
	// otherwise it stays FailureAgentError, because a retry from scratch
	// would repeat the tools' side effects (lesson 14).
	ProviderNetworkError bool          `json:"provider_network_error,omitempty"`
	ExitCode             int           `json:"exit_code"`
	Duration             time.Duration `json:"duration"`
	EventsDropped        int64         `json:"events_dropped"`
}

// PermissionRequest is a tool call the agent wants to run.
type PermissionRequest struct {
	Tool   string          `json:"tool"`
	Input  json.RawMessage `json:"input"`
	CallID string          `json:"call_id,omitempty"`
}

// PermissionDecision answers a PermissionRequest. UpdatedInput, when set,
// replaces the tool input (e.g. to force a safer variant).
type PermissionDecision struct {
	Allow        bool            `json:"allow"`
	Reason       string          `json:"reason,omitempty"`
	UpdatedInput json.RawMessage `json:"updated_input,omitempty"`
}

// PermissionFunc is the single policy hook. It may block (e.g. to ask a
// server); the driver keeps reading the agent's output meanwhile.
type PermissionFunc func(ctx context.Context, req PermissionRequest) PermissionDecision

// DenyAll is used when RunSpec.OnPermission is nil: a run never stalls
// silently and never runs in "allow everything" mode by accident.
func DenyAll(context.Context, PermissionRequest) PermissionDecision {
	return PermissionDecision{Allow: false, Reason: "no permission policy configured"}
}

// Limits bound a session. Zero means "no limit".
type Limits struct {
	// IdleTimeout: no output from the agent for this long -> timeout. Paused
	// while a permission decision awaits OnPermission; not running once the
	// result is in (the run is decided, only the exit is awaited).
	IdleTimeout time.Duration
	// HardTimeout bounds the whole run; after the result it only stops a
	// slow exit, without turning the run into a timeout.
	HardTimeout time.Duration
}

// RunSpec describes one run.
type RunSpec struct {
	Workdir string
	Prompt  string
	Model   string
	Effort  string

	// ResumeSessionID continues an existing session when set.
	ResumeSessionID string

	Limits Limits

	// MCPConfig is the provider's MCP config JSON, passed inline. nil (and no
	// MCPConfigFile) = no MCP servers at all (the agent never inherits the
	// user's own MCP servers). Inline config ends up in argv, visible in ps:
	// use MCPConfigFile whenever the config carries a secret.
	MCPConfig json.RawMessage
	// MCPConfigFile is the path of a provider MCP config file (mode 0600,
	// outside the workdir). When set it wins over MCPConfig.
	MCPConfigFile string

	// ExtraArgs are appended after filtering against the provider's blocklist.
	ExtraArgs []string
	// Env is merged over the filtered parent environment. The daemon's own
	// variables are never inherited from the parent: pass here, on purpose,
	// only what the agent needs. A driver may force a few variables that
	// keep its invariants (e.g. no background tasks), whatever Env says.
	Env map[string]string

	OnPermission PermissionFunc

	// EventBuffer is the size of the Events() channel (default 1024).
	EventBuffer int
}

// Caps describes what a provider supports.
type Caps struct {
	CanResume                 bool
	ResumeRejectionDetectable bool
	StreamsToolStart          bool
	PermissionHook            bool
	BriefFile                 string // file the CLI reads project instructions from
	MinVersion                string
}

// Session is a running agent.
type Session interface {
	Events() <-chan Event
	Wait() Result
	Cancel()
}

// Driver starts sessions for one provider.
type Driver interface {
	Name() string
	Caps() Caps
	Start(ctx context.Context, spec RunSpec) (Session, error)
}

var (
	regMu    sync.RWMutex
	registry = map[string]Driver{}
)

// Register makes a driver available by name. Panics on duplicates.
func Register(d Driver) {
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := registry[d.Name()]; dup {
		panic(fmt.Sprintf("drivers: %q registered twice", d.Name()))
	}
	registry[d.Name()] = d
}

// Get returns a registered driver.
func Get(name string) (Driver, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	d, ok := registry[name]
	return d, ok
}

// Names lists registered drivers, sorted.
func Names() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]string, 0, len(registry))
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
