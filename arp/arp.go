// Package arp holds the wire types of the Agent Run Protocol v1, shared by the
// daemon-side client and by any server implementation (including the in-memory
// fake used in tests).
//
// The normative rules live in docs/protocol-spec/README.md; the shapes mirror
// docs/protocol-spec/openapi.yaml. When the two disagree, the README wins and
// this package must follow it.
package arp

import (
	"encoding/json"
	"fmt"
)

// BasePath is the path prefix of every ARP v1 endpoint.
const BasePath = "/api/arp/v1"

// HTTP headers.
const (
	HeaderClient       = "ARP-Client"
	HeaderCapabilities = "ARP-Capabilities"
)

// Token prefixes.
const (
	DeviceTokenPrefix = "dvt_"
	RunTokenPrefix    = "rnt_"
)

// Capabilities (README §10). Absent means unsupported.
const (
	CapV1                     = "arp.v1"
	CapWorkspaceLocalWorktree = "workspace.local_worktree"
	CapWorkspaceManagedClone  = "workspace.managed_clone"
	CapPolicyEnforce          = "policy.enforce"
	CapEventsRaw              = "events.raw"
	CapWakeSSE                = "wake.sse"
	CapWakeWebSocket          = "wake.websocket"
	CapRunSteer               = "run.steer"
	CapUpdateSigned           = "update.signed"
)

// Wake channel (README §9).
const (
	WakeSubprotocol = "arp.wake.v1"

	WakeReady         = "ready"
	WakeRunAvailable  = "run.available"
	WakeDaemonRefresh = "daemon.refresh"
)

// WakeMessage is one message on the wake channel. Over WebSocket it is the
// JSON text frame itself; over SSE, Event is the "event:" field and Data the
// "data:" line.
type WakeMessage struct {
	Event string          `json:"event"`
	Data  json.RawMessage `json:"data"`
}

// RunAvailableData is the payload of a run.available wake message.
type RunAvailableData struct {
	RuntimeID string `json:"runtime_id"`
}

// RunStatus is the state of a run (README §5).
type RunStatus string

const (
	StatusQueued     RunStatus = "queued"
	StatusDeferred   RunStatus = "deferred"
	StatusDispatched RunStatus = "dispatched"
	StatusRunning    RunStatus = "running"
	StatusCompleted  RunStatus = "completed"
	StatusFailed     RunStatus = "failed"
	StatusCancelled  RunStatus = "cancelled"
)

// Terminal reports whether s is a final state.
func (s RunStatus) Terminal() bool {
	return s == StatusCompleted || s == StatusFailed || s == StatusCancelled
}

// FailureReason is the closed enum carried by /fail (README §5).
type FailureReason string

const (
	FailRuntimeOffline   FailureReason = "runtime_offline"
	FailRuntimeRecovery  FailureReason = "runtime_recovery"
	FailDispatchTimeout  FailureReason = "dispatch_timeout"
	FailProviderNetwork  FailureReason = "provider_network"
	FailAgentError       FailureReason = "agent_error"
	FailAgentTimeout     FailureReason = "agent_timeout"
	FailContextOverflow  FailureReason = "context_overflow"
	FailRefused          FailureReason = "refused"
	FailResumeRejected   FailureReason = "resume_rejected"
	FailWorkspaceError   FailureReason = "workspace_error"
	FailAssetUnavailable FailureReason = "asset_unavailable"
	FailPolicyDenied     FailureReason = "policy_denied"
)

// ErrorCode is the extended "code" member of a problem document (README §3).
type ErrorCode string

const (
	CodeInvalidRequest     ErrorCode = "invalid_request"
	CodeTokenInvalid       ErrorCode = "token_invalid"
	CodeTokenExpired       ErrorCode = "token_expired"
	CodeForbidden          ErrorCode = "forbidden"
	CodeRuntimeNotOwned    ErrorCode = "runtime_not_owned"
	CodeNotFound           ErrorCode = "not_found"
	CodeStaleDispatch      ErrorCode = "stale_dispatch"
	CodeInvalidTransition  ErrorCode = "invalid_transition"
	CodeCapabilityRequired ErrorCode = "capability_required"
	CodeRateLimited        ErrorCode = "rate_limited"
)

// ProblemContentType is the media type of error responses (RFC 9457).
const ProblemContentType = "application/problem+json"

// Problem is an RFC 9457 problem document with the ARP "code" extension.
// It implements error so that clients can return it directly.
type Problem struct {
	Type   string    `json:"type"`
	Title  string    `json:"title"`
	Status int       `json:"status"`
	Detail string    `json:"detail,omitempty"`
	Code   ErrorCode `json:"code"`
}

func (p *Problem) Error() string {
	if p.Detail != "" {
		return fmt.Sprintf("arp: %d %s: %s", p.Status, p.Code, p.Detail)
	}
	return fmt.Sprintf("arp: %d %s", p.Status, p.Code)
}

// ---- pairing and tokens (README §4) ----

type PairExchangeRequest struct {
	Code         string `json:"code"`
	CodeVerifier string `json:"code_verifier"`
	DaemonID     string `json:"daemon_id"`
	DeviceName   string `json:"device_name"`
}

// DeviceToken is the answer of pair/exchange and tokens/renew. Value is set
// only by pair/exchange: v1 never rotates the device token, and renew only
// extends ExpiresAt (README §4.3).
type DeviceToken struct {
	Value     string `json:"device_token,omitempty"`
	ExpiresAt Time   `json:"expires_at"`
}

// ---- daemon (README §6) ----

type RuntimeStatus string

const (
	RuntimeAvailable   RuntimeStatus = "available"
	RuntimeUnavailable RuntimeStatus = "unavailable"
)

type RuntimeReport struct {
	Provider          string        `json:"provider"`
	Version           string        `json:"version"`
	Status            RuntimeStatus `json:"status"`
	UnavailableReason *string       `json:"unavailable_reason,omitempty"`
}

type RegisterRequest struct {
	DaemonID   string          `json:"daemon_id"`
	DeviceName string          `json:"device_name"`
	Runtimes   []RuntimeReport `json:"runtimes"`
}

type RegisteredRuntime struct {
	ID                string        `json:"id"`
	Provider          string        `json:"provider"`
	Status            RuntimeStatus `json:"status"`
	UnavailableReason *string       `json:"unavailable_reason,omitempty"`
}

type RegisterResponse struct {
	Daemon struct {
		ID string `json:"id"`
	} `json:"daemon"`
	Runtimes           []RegisteredRuntime `json:"runtimes"`
	ServerCapabilities []string            `json:"server_capabilities"`
	Config             Config              `json:"config"`
}

// Config carries the protocol timings decided by the server (README §11).
// Zero fields mean "not sent": use WithDefaults before reading them.
type Config struct {
	HeartbeatIntervalS int        `json:"heartbeat_interval_s,omitempty"`
	RuntimeStaleAfterS int        `json:"runtime_stale_after_s,omitempty"`
	ReconnectGraceS    int        `json:"reconnect_grace_s,omitempty"`
	ClaimPollS         int        `json:"claim_poll_s,omitempty"`
	PrepareLeaseS      int        `json:"prepare_lease_s,omitempty"`
	PrepareLeaseRenewS int        `json:"prepare_lease_renew_s,omitempty"`
	PrepareMaxS        int        `json:"prepare_max_s,omitempty"`
	RedeliveryAfterS   int        `json:"redelivery_after_s,omitempty"`
	DispatchTimeoutS   int        `json:"dispatch_timeout_s,omitempty"`
	StatusPollS        int        `json:"status_poll_s,omitempty"`
	EventFlushMs       int        `json:"event_flush_ms,omitempty"`
	LateEventGraceS    int        `json:"late_event_grace_s,omitempty"`
	CancelAckTimeoutS  int        `json:"cancel_ack_timeout_s,omitempty"`
	RunTokenMaxTTLS    int        `json:"run_token_max_ttl_s,omitempty"`
	MaxConcurrentRuns  int        `json:"max_concurrent_runs,omitempty"`
	Wake               WakeConfig `json:"wake"`
}

type WakeConfig struct {
	KeepaliveS int `json:"keepalive_s,omitempty"`
}

// DefaultConfig returns the defaults of README §11.
func DefaultConfig() Config {
	return Config{
		HeartbeatIntervalS: 15,
		RuntimeStaleAfterS: 150,
		ReconnectGraceS:    10800,
		ClaimPollS:         30,
		PrepareLeaseS:      45,
		PrepareLeaseRenewS: 15,
		PrepareMaxS:        600,
		RedeliveryAfterS:   90,
		DispatchTimeoutS:   300,
		StatusPollS:        5,
		EventFlushMs:       250,
		LateEventGraceS:    60,
		CancelAckTimeoutS:  120,
		RunTokenMaxTTLS:    86400,
		MaxConcurrentRuns:  20,
		Wake:               WakeConfig{KeepaliveS: 25},
	}
}

// WithDefaults fills every zero field with its default.
func (c Config) WithDefaults() Config {
	d := DefaultConfig()
	fill := func(v *int, def int) {
		if *v <= 0 {
			*v = def
		}
	}
	fill(&c.HeartbeatIntervalS, d.HeartbeatIntervalS)
	fill(&c.RuntimeStaleAfterS, d.RuntimeStaleAfterS)
	fill(&c.ReconnectGraceS, d.ReconnectGraceS)
	fill(&c.ClaimPollS, d.ClaimPollS)
	fill(&c.PrepareLeaseS, d.PrepareLeaseS)
	fill(&c.PrepareLeaseRenewS, d.PrepareLeaseRenewS)
	fill(&c.PrepareMaxS, d.PrepareMaxS)
	fill(&c.RedeliveryAfterS, d.RedeliveryAfterS)
	fill(&c.DispatchTimeoutS, d.DispatchTimeoutS)
	fill(&c.StatusPollS, d.StatusPollS)
	fill(&c.EventFlushMs, d.EventFlushMs)
	fill(&c.LateEventGraceS, d.LateEventGraceS)
	fill(&c.CancelAckTimeoutS, d.CancelAckTimeoutS)
	fill(&c.RunTokenMaxTTLS, d.RunTokenMaxTTLS)
	fill(&c.MaxConcurrentRuns, d.MaxConcurrentRuns)
	fill(&c.Wake.KeepaliveS, d.Wake.KeepaliveS)
	return c
}

type HeartbeatRuntime struct {
	ID     string        `json:"id"`
	Status RuntimeStatus `json:"status"`
}

type HeartbeatRequest struct {
	Runtimes     []HeartbeatRuntime `json:"runtimes"`
	ActiveRunIDs []string           `json:"active_run_ids"`
}

type HeartbeatResponse struct {
	ServerTime         Time      `json:"server_time"`
	ServerCapabilities []string  `json:"server_capabilities"`
	Commands           []Command `json:"commands"`
}

// Daemon commands carried by heartbeat (README §6.2). Unknown types MUST be
// ignored. Commands are level-triggered: the server repeats them in every
// heartbeat response until their condition clears, so the daemon must treat
// them as idempotent.
const (
	CmdRefreshRuntimes = "refresh_runtimes"
	CmdUpdateAvailable = "update_available"
	CmdStopRun         = "stop_run"
)

type Command struct {
	Type      string `json:"type"`
	RunID     string `json:"run_id,omitempty"`
	Version   string `json:"version,omitempty"`
	URL       string `json:"url,omitempty"`
	Signature string `json:"signature,omitempty"`
}

type RecoverOrphansRequest struct {
	PendingTerminalRunIDs []string `json:"pending_terminal_run_ids"`
}

type RecoverOrphansResponse struct {
	RecoveredRunIDs []string `json:"recovered_run_ids"`
}

// MaxClaimRuns is the upper bound of ClaimRequest.MaxRuns.
const MaxClaimRuns = 32

type ClaimRequest struct {
	MaxRuns    int      `json:"max_runs"`
	RuntimeIDs []string `json:"runtime_ids,omitempty"`
}

type ClaimResponse struct {
	Runs            []RunAssignment `json:"runs"`
	NextPollAfterMs int             `json:"next_poll_after_ms"`
}

// ---- run assignment (README §6.5) ----

type Subject struct {
	Type  string  `json:"type"`
	ID    string  `json:"id"`
	Key   *string `json:"key,omitempty"`
	Title *string `json:"title,omitempty"`
}

type RunAssignment struct {
	Run        AssignedRun `json:"run"`
	RunToken   RunToken    `json:"run_token"`
	Agent      Agent       `json:"agent"`
	Prompt     string      `json:"prompt"`
	Brief      Brief       `json:"brief"`
	Skills     []Skill     `json:"skills,omitempty"`
	MCPServers []MCPServer `json:"mcp_servers,omitempty"`
	Workspace  Workspace   `json:"workspace"`
	Resume     *Resume     `json:"resume,omitempty"`
	Limits     Limits      `json:"limits"`
	Policy     *Policy     `json:"policy,omitempty"`
}

type AssignedRun struct {
	ID            string  `json:"id"`
	Attempt       int     `json:"attempt"`
	DispatchToken string  `json:"dispatch_token"`
	Subject       Subject `json:"subject"`
}

type RunToken struct {
	Value     string `json:"value"`
	ExpiresAt Time   `json:"expires_at"`
}

type Agent struct {
	ID         string            `json:"id"`
	Provider   string            `json:"provider"`
	Model      *string           `json:"model,omitempty"`
	Effort     *string           `json:"effort,omitempty"`
	CustomArgs []string          `json:"custom_args,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
}

type Brief struct {
	Content string `json:"content"`
	SHA256  string `json:"sha256"`
}

type Skill struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	URL    string `json:"url"`
}

// RunTokenPlaceholder is the only placeholder allowed in MCPServer.Headers.
const RunTokenPlaceholder = "{{run_token}}"

type MCPServer struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers,omitempty"`
}

type WorkspaceMode string

const (
	ModeLocalWorktree WorkspaceMode = "local_worktree"
	ModeManagedClone  WorkspaceMode = "managed_clone"
)

type Workspace struct {
	Mode        WorkspaceMode `json:"mode"`
	Repos       []Repo        `json:"repos"`
	PrimaryRepo string        `json:"primary_repo"`
	Subpath     *string       `json:"subpath,omitempty"`
	Branch      Branch        `json:"branch"`
}

type Repo struct {
	Key     string  `json:"key"`
	URL     string  `json:"url"`
	BaseRef *string `json:"base_ref,omitempty"`
}

type Branch struct {
	Name     string `json:"name"`
	Continue bool   `json:"continue"`
}

type Resume struct {
	SessionID *string `json:"session_id,omitempty"`
	Expected  bool    `json:"expected"`
}

type Limits struct {
	IdleTimeoutS          int  `json:"idle_timeout_s,omitempty"`
	HardTimeoutS          *int `json:"hard_timeout_s,omitempty"`
	FirstProgressTimeoutS int  `json:"first_progress_timeout_s,omitempty"`
}

type Policy struct {
	Profile string `json:"profile,omitempty"`
}

// ---- run lifecycle (README §6.4, §8, §11) ----

// FencedRequest is the body of /prepare-lease.
type FencedRequest struct {
	DispatchToken string `json:"dispatch_token"`
}

type PrepareLeaseResponse struct {
	LeaseExpiresAt Time `json:"lease_expires_at"`
}

// StartRequest: README §6.4 lists capabilities in the body as well as in the
// ARP-Capabilities header; the daemon sends both.
type StartRequest struct {
	DispatchToken string   `json:"dispatch_token"`
	RuntimeID     string   `json:"runtime_id"`
	Capabilities  []string `json:"capabilities,omitempty"`
}

type StatusResponse struct {
	Status          RunStatus `json:"status"`
	CancelRequested bool      `json:"cancel_requested"`
}

// Event types (README §8).
type EventType string

const (
	EventText       EventType = "text"
	EventThinking   EventType = "thinking"
	EventToolStart  EventType = "tool_start"
	EventToolEnd    EventType = "tool_end"
	EventStatus     EventType = "status"
	EventPermission EventType = "permission"
	EventLog        EventType = "log"
	EventError      EventType = "error"
	EventTurnEnd    EventType = "turn_end"
)

// Event limits (README §8 and the /events operation).
const (
	MaxEventFieldBytes = 64 << 10 // content and output
	MaxEventsPerBatch  = 500
	MaxEventBatchBytes = 1 << 20
)

// Event is a flat union: only the fields relevant to Type are set.
type Event struct {
	Seq             int64           `json:"seq"`
	At              Time            `json:"at,omitzero"`
	Type            EventType       `json:"type"`
	ParentCallID    *string         `json:"parent_call_id,omitempty"`
	Content         string          `json:"content,omitempty"`
	CallID          string          `json:"call_id,omitempty"`
	Tool            string          `json:"tool,omitempty"`
	Input           json.RawMessage `json:"input,omitempty"`
	Output          string          `json:"output,omitempty"`
	OutputTruncated bool            `json:"output_truncated,omitempty"`
	Status          string          `json:"status,omitempty"` // ok | error (tool_end)
	Code            string          `json:"code,omitempty"`
	Message         string          `json:"message,omitempty"`
	Detail          string          `json:"detail,omitempty"` // error events
	Level           string          `json:"level,omitempty"`
	Request         json.RawMessage `json:"request,omitempty"`
	Decision        string          `json:"decision,omitempty"` // allow | deny
	Rule            string          `json:"rule,omitempty"`
	StopReason      string          `json:"stop_reason,omitempty"`
	Raw             json.RawMessage `json:"raw,omitempty"`
}

type EventsRequest struct {
	DispatchToken string  `json:"dispatch_token"`
	Events        []Event `json:"events"`
}

type EventsResponse struct {
	Accepted   int `json:"accepted"`
	Duplicates int `json:"duplicates"`
}

type EventsPage struct {
	Events       []Event `json:"events"`
	NextAfterSeq *int64  `json:"next_after_seq"`
}

type Usage struct {
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	Input         int64  `json:"input"`
	Output        int64  `json:"output"`
	CacheRead     int64  `json:"cache_read"`
	CacheWrite    int64  `json:"cache_write"`
	CostUSDMicros *int64 `json:"cost_usd_micros,omitempty"`
}

type UsageRequest struct {
	DispatchToken string  `json:"dispatch_token"`
	Usage         []Usage `json:"usage"`
}

type SessionRequest struct {
	DispatchToken string `json:"dispatch_token"`
	SessionID     string `json:"session_id"`
}

type Stats struct {
	DurationMs int64 `json:"duration_ms,omitempty"`
	ToolCalls  int   `json:"tool_calls,omitempty"`
}

type CompleteRequest struct {
	DispatchToken string  `json:"dispatch_token"`
	Output        string  `json:"output"`
	SessionID     *string `json:"session_id,omitempty"`
	Branch        *string `json:"branch,omitempty"`
	Stats         *Stats  `json:"stats,omitempty"`
}

// MaxFailMessage is the maximum length of FailRequest.Message.
const MaxFailMessage = 4000

type FailRequest struct {
	DispatchToken   string        `json:"dispatch_token"`
	FailureReason   FailureReason `json:"failure_reason"`
	Message         string        `json:"message"`
	SessionID       *string       `json:"session_id,omitempty"`
	Branch          *string       `json:"branch,omitempty"`
	SessionPoisoned bool          `json:"session_poisoned"`
}

type CancelAckRequest struct {
	DispatchToken    string  `json:"dispatch_token"`
	SessionID        *string `json:"session_id,omitempty"`
	Branch           *string `json:"branch,omitempty"`
	CleanupConfirmed bool    `json:"cleanup_confirmed"`
}

// TerminalState is the answer of complete, fail and cancel-ack.
type TerminalState struct {
	Status          RunStatus `json:"status"`
	AlreadyTerminal bool      `json:"already_terminal,omitempty"`
}

type RunSelf struct {
	RunID     string    `json:"run_id"`
	AgentID   string    `json:"agent_id"`
	Subject   Subject   `json:"subject"`
	Status    RunStatus `json:"status"`
	ExpiresAt Time      `json:"expires_at"`
}
