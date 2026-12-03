//go:build unix

// Package claude drives the Claude Code CLI through its stream-json protocol:
//
//	claude -p --output-format stream-json --input-format stream-json --verbose
//	       --include-partial-messages --permission-mode default
//	       --permission-prompt-tool stdio --setting-sources ""
//
// The prompt is sent as a "user" frame on stdin, and stdin stays open:
// permission requests arrive as control_request{subtype: can_use_tool} on
// stdout and must be answered with a control_response on stdin. The
// "result" frame decides the outcome.
//
// Outcome rules:
//   - the first result frame decides status and output. Later result frames
//     (result_index > 0, e.g. written after background work) only add usage
//     and are logged; they never change status or output, except that a
//     background launch reported on any frame fails the run;
//   - a tool that ran in the background (tool_use_result.status
//     "async_launched", a backgroundTaskId, or subagent_stats reporting a
//     background start) fails the run: its answer would be premature and the
//     process group is killed after the result anyway;
//   - refusals count only on the main thread, never inside a subagent;
//   - an error result caused by the provider API or the network (5xx,
//     overload, connection, timeout; 429 only through api_error_status) is
//     provider_network, retryable, only when no tool call started in the
//     run; otherwise it stays agent_error with Result.ProviderNetworkError
//     set (lesson 14). The structured api_error_status field exists in
//     2.1.332 (null on success); its values on failure and the
//     "API Error: ..." texts are assumptions, matched tightly.
//
// Facts verified against Claude Code 2.1.332 (see testdata/):
//   - system/init carries session_id and model before anything else;
//   - result.modelUsage is cumulative over the whole session when resuming,
//     while result.model_usage_since_last_result is per model and covers
//     only the calls counted since the previous result of this process: it
//     is summed over every result frame. When it is absent, result.usage (main
//     loop only, per invocation) is attributed to the init model;
//   - allow-rules and hooks in the user/project/local settings files approve
//     tools without a can_use_tool request: no setting source is loaded
//     (managed policy settings are always loaded and cannot be turned off);
//   - with no setting source the workdir CLAUDE.md is not loaded either: the
//     driver passes it with --append-system-prompt-file;
//   - a missing resume target yields result{is_error, errors:["No
//     conversation found ..."]} and exit code 1;
//   - a denied permission comes back as a tool_result with is_error and
//     tool_result_meta[].permission_decision.decision == "reject".
package claude

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dursofabio/agent-daemon/drivers"
	"github.com/dursofabio/agent-daemon/drivers/discovery"
	"github.com/dursofabio/agent-daemon/drivers/process"
)

// Name is the provider id.
const Name = "claude"

// binaryName is the CLI command; its override variable is AGENTD_CLAUDE_PATH.
const binaryName = "claude"

// Driver drives the Claude Code CLI.
type Driver struct {
	// Binary is the path of the CLI; empty = resolve "claude" with Resolver
	// (override AGENTD_CLAUDE_PATH, then PATH, then the login shell).
	Binary string
	// Resolver finds the CLI when Binary is empty; nil =
	// discovery.DefaultResolver (results cached).
	Resolver *discovery.Resolver
	// StopGrace is the time between SIGTERM and SIGKILL. Default 5s.
	StopGrace time.Duration
	// ExitGrace is how long the CLI may linger after its result frame before
	// being stopped. Default 10s.
	ExitGrace time.Duration
}

func init() { drivers.Register(&Driver{}) }

func (d *Driver) Name() string { return Name }

func (d *Driver) Caps() drivers.Caps {
	return drivers.Caps{
		CanResume:                 true,
		ResumeRejectionDetectable: true,
		StreamsToolStart:          true,
		PermissionHook:            true,
		BriefFile:                 briefFile, // passed with --append-system-prompt-file
		MinVersion:                "2.1.332", // the version the transcripts were recorded with
	}
}

// Start launches the CLI and sends the prompt.
func (d *Driver) Start(ctx context.Context, spec drivers.RunSpec) (drivers.Session, error) {
	bin := d.Binary
	env := spec.Env
	if bin == "" {
		r := d.Resolver
		if r == nil {
			r = discovery.DefaultResolver
		}
		loc, err := r.Find(ctx, discovery.Query{Name: binaryName})
		if err != nil {
			return nil, fmt.Errorf("claude: CLI not found: %w", err)
		}
		bin = loc.Path
		// Found through the login shell: it may only run with that PATH
		// (lesson 4), unless the caller chose a PATH on purpose.
		if _, set := env["PATH"]; loc.LoginPATH != "" && !set {
			env = maps.Clone(env)
			if env == nil {
				env = map[string]string{}
			}
			env["PATH"] = loc.LoginPATH
		}
	}
	args, err := buildArgs(spec)
	if err != nil {
		return nil, err
	}
	proc, err := process.Start(process.Spec{
		Path: bin,
		Args: args,
		Dir:  spec.Workdir,
		Env:  buildEnv(os.Environ(), env),
	})
	if err != nil {
		return nil, fmt.Errorf("claude: start: %w", err)
	}

	sctx, cancel := context.WithCancel(ctx)
	s := &session{
		d:        d,
		spec:     spec,
		proc:     proc,
		em:       drivers.NewEmitter(spec.EventBuffer),
		nonce:    randomHex(6),
		ctx:      sctx,
		ctxStop:  cancel,
		cancelCh: make(chan struct{}),
		ctlWake:  make(chan struct{}, 1),
		done:     make(chan struct{}),
		started:  time.Now(),
	}
	if s.spec.OnPermission == nil {
		s.spec.OnPermission = drivers.DenyAll
	}
	if err := proc.Write(userFrame(spec.Prompt)); err != nil {
		proc.Stop(d.stopGrace())
		cancel()
		return nil, fmt.Errorf("claude: write prompt: %w", err)
	}
	go s.loop()
	return s, nil
}

func (d *Driver) stopGrace() time.Duration {
	if d.StopGrace > 0 {
		return d.StopGrace
	}
	return 5 * time.Second
}

func (d *Driver) exitGrace() time.Duration {
	if d.ExitGrace > 0 {
		return d.ExitGrace
	}
	return 10 * time.Second
}

// ---------------------------------------------------------------- arguments

// Flags the driver owns. A user-supplied one is an error, not a silent drop.
var blockedFlags = map[string]bool{ // value: flag takes a value
	"-p": false, "--print": false, "--verbose": false,
	"--output-format": true, "--input-format": true, "--include-partial-messages": false,
	"--permission-mode": true, "--permission-prompt-tool": true,
	"--dangerously-skip-permissions": false, "--allow-dangerously-skip-permissions": false,
	"--mcp-config": true, "--strict-mcp-config": false,
	"--resume": true, "-r": true, "--continue": false, "-c": false,
	"--session-id": true, "--fork-session": false,
	"--model": true, "--effort": true,
	// these can widen permissions around the hook
	"--allowedTools": true, "--allowed-tools": true,
	"--settings": true, "--setting-sources": true, "--add-dir": true,
	// the driver passes the brief file with it
	"--append-system-prompt-file": true,
}

// briefFile is the project instructions file (Caps.BriefFile).
const briefFile = "CLAUDE.md"

func buildArgs(spec drivers.RunSpec) ([]string, error) {
	args := []string{
		"-p",
		"--output-format", "stream-json",
		"--input-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		// Explicit: otherwise the developer's settings.json defaultMode
		// (acceptEdits, bypassPermissions...) would silently skip the hook.
		"--permission-mode", "default",
		"--permission-prompt-tool", "stdio",
		// Load no settings file (user, project, local): their allow-rules
		// approve tools without ever sending can_use_tool, and their hooks
		// (PreToolUse can answer "allow") bypass the hook as well. Managed
		// policy settings are always loaded by the CLI. Login (OAuth and
		// keychain) does not come from a setting source. Side effect: the
		// CLI no longer loads the workdir CLAUDE.md (project memory belongs
		// to the "project" source), so the driver passes it explicitly below.
		"--setting-sources", "",
		"--disallowedTools", "AskUserQuestion", // nobody is there to answer
		"--strict-mcp-config", // never inherit the user's own MCP servers
	}
	switch {
	case spec.MCPConfigFile != "":
		// A path keeps secrets (the run token in headers) out of argv.
		args = append(args, "--mcp-config", spec.MCPConfigFile)
	case len(spec.MCPConfig) > 0:
		args = append(args, "--mcp-config", string(spec.MCPConfig))
	}
	// The brief: without the "project" setting source the CLI skips the
	// workdir CLAUDE.md, so it goes in as an appended system prompt file.
	if spec.Workdir != "" {
		p := filepath.Join(spec.Workdir, briefFile)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			args = append(args, "--append-system-prompt-file", p)
		}
	}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.Effort != "" {
		args = append(args, "--effort", spec.Effort)
	}
	if spec.ResumeSessionID != "" {
		args = append(args, "--resume", spec.ResumeSessionID)
	}
	for _, a := range spec.ExtraArgs {
		name := a
		if i := strings.IndexByte(a, '='); i > 0 {
			name = a[:i]
		}
		if _, blocked := blockedFlags[name]; blocked {
			return nil, fmt.Errorf("claude: argument %q is managed by the driver", name)
		}
	}
	return append(args, spec.ExtraArgs...), nil
}

// Environment markers a parent Claude Code (or SDK host) sets for itself.
// Inheriting them makes the child think it is nested inside another session.
// User-facing CLAUDE_CODE_* configuration (e.g. CLAUDE_CODE_USE_BEDROCK) is
// deliberately kept.
var deniedEnv = map[string]bool{
	"CLAUDECODE":                   true,
	"CLAUDE_CODE_ENTRYPOINT":       true,
	"CLAUDE_CODE_EXECPATH":         true,
	"CLAUDE_CODE_SESSION_ID":       true,
	"CLAUDE_CODE_SSE_PORT":         true,
	"CLAUDE_CODE_CHILD_SESSION":    true,
	"CLAUDE_CODE_SESSION_ATTENDED": true,
	"CLAUDE_CODE_CHILD_NOTES_DIR":  true,
	"CLAUDE_CODE_MESSAGING_SOCKET": true,
	"CLAUDE_CODE_MESSAGING_TOKEN":  true,
	"CLAUDE_AGENT_SDK_VERSION":     true,
	"CLAUDE_PID":                   true,
	"CLAUDE_EFFORT":                true,
}

// Prefixes of the daemon's own variables (device token, server URL...). They
// are never inherited by the agent: whatever the agent needs (e.g. the run
// token) is passed on purpose through RunSpec.Env.
var daemonEnvPrefixes = []string{"AGENTD_", "ARP_"}

// forcedEnv is always set, whatever the parent or RunSpec.Env say.
var forcedEnv = map[string]string{
	// No background shells or subagents: the run ends at the result frame
	// and the process group is killed, so background work would be lost and
	// the answer premature.
	"CLAUDE_CODE_DISABLE_BACKGROUND_TASKS": "1",
}

func buildEnv(parent []string, extra map[string]string) []string {
	out := make([]string, 0, len(parent)+len(extra)+len(forcedEnv))
	for _, kv := range parent {
		k, _, _ := strings.Cut(kv, "=")
		if deniedEnv[k] || strings.HasPrefix(k, "CLAUDECODE_") || hasDaemonPrefix(k) {
			continue
		}
		if _, overridden := extra[k]; overridden {
			continue
		}
		if _, forced := forcedEnv[k]; forced {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range extra {
		if _, forced := forcedEnv[k]; forced {
			continue
		}
		out = append(out, k+"="+v)
	}
	for k, v := range forcedEnv {
		out = append(out, k+"="+v)
	}
	return out
}

func hasDaemonPrefix(k string) bool {
	for _, p := range daemonEnvPrefixes {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

func userFrame(prompt string) []byte {
	b, _ := json.Marshal(map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": []map[string]string{{"type": "text", "text": prompt}},
		},
	})
	return append(b, '\n')
}

// ---------------------------------------------------------------- session

type session struct {
	d       *Driver
	spec    drivers.RunSpec
	proc    *process.Proc
	em      *drivers.Emitter
	nonce   string
	ctx     context.Context
	ctxStop context.CancelFunc
	started time.Time

	cancelOnce sync.Once
	cancelCh   chan struct{}
	cancelled  atomic.Bool

	done   chan struct{}
	result drivers.Result

	// control replies in flight; stdin closes when the last one is written
	ctlMu          sync.Mutex
	ctlPending     int
	closeRequested bool
	// ctlWake tells loop() that a control reply was written (buffered, 1).
	ctlWake chan struct{}

	// parse state, owned by loop()
	sawInit           bool
	sessionID         string
	model             string
	res               *frame // the first result frame: it decides the outcome
	usageTotal        drivers.Usage
	toolCalls         int
	toolStreamed      bool // a tool_use block started streaming (it may run before its assistant frame)
	refusalNoFallback bool
	asyncTool         string // first tool reported as launched in the background
	toolNames         map[string]string
	timedOut          bool
	badMode           string
}

func (s *session) Events() <-chan drivers.Event { return s.em.C() }

func (s *session) Wait() drivers.Result {
	<-s.done
	return s.result
}

func (s *session) Cancel() {
	s.cancelOnce.Do(func() {
		s.cancelled.Store(true)
		close(s.cancelCh)
	})
}

func (s *session) loop() {
	defer close(s.done)
	defer s.em.Close()
	defer s.ctxStop()

	var idleC, hardC, exitC <-chan time.Time
	var idle *time.Timer
	if d := s.spec.Limits.IdleTimeout; d > 0 {
		idle = time.NewTimer(d)
		defer idle.Stop()
		idleC = idle.C
	}
	if d := s.spec.Limits.HardTimeout; d > 0 {
		hard := time.NewTimer(d)
		defer hard.Stop()
		hardC = hard.C
	}
	stopping := false
	stop := func() {
		if !stopping {
			stopping = true
			go s.proc.Stop(s.d.stopGrace())
		}
	}
	cancelCh := s.cancelCh
	ctxDone := s.ctx.Done()

	lines := s.proc.Lines()
	for lines != nil {
		select {
		case l, ok := <-lines:
			if !ok {
				lines = nil
				continue
			}
			hadResult := s.res != nil
			s.handle(l)
			s.rearmIdle(idle)
			if !hadResult && s.res != nil {
				s.closeStdinAfterControls()
				exitC = time.After(s.d.exitGrace())
			}
		case <-s.ctlWake:
			s.rearmIdle(idle)
		case <-idleC:
			if s.pendingControls() > 0 {
				// A reply was being decided when the timer fired: the
				// timer stays stopped until the reply is written.
				continue
			}
			idleC = nil
			if s.res != nil {
				// The result is in: only ExitGrace bounds the exit now.
				continue
			}
			s.timedOut = true
			stop()
		case <-hardC:
			// After the result frame the run is decided: a slow exit is
			// stopped but does not turn it into a timeout.
			if s.res == nil {
				s.timedOut = true
			}
			hardC = nil
			stop()
		case <-exitC:
			exitC = nil
			stop()
		case <-cancelCh:
			cancelCh = nil
			stop()
		case <-ctxDone:
			ctxDone = nil
			s.Cancel()
			stop()
		}
	}
	// Stdout is closed. Make sure the whole group is gone and the leader is
	// reaped: after a natural exit process already cleans up what the CLI
	// left behind (background shells, MCP servers); otherwise this stops it.
	s.proc.Stop(s.d.stopGrace())
	s.result = s.finish()
}

// rearmIdle restarts the idle timer, or keeps it stopped while a control
// request (a permission decision) awaits our reply: the CLI prints nothing
// meanwhile, and a slow policy is not an idle agent. After the result frame
// the timer stays stopped: ExitGrace bounds the exit.
func (s *session) rearmIdle(idle *time.Timer) {
	if idle == nil {
		return
	}
	if s.res != nil || s.pendingControls() > 0 {
		idle.Stop()
		return
	}
	idle.Reset(s.spec.Limits.IdleTimeout)
}

func (s *session) pendingControls() int {
	s.ctlMu.Lock()
	defer s.ctlMu.Unlock()
	return s.ctlPending
}

func (s *session) closeStdinAfterControls() {
	s.ctlMu.Lock()
	defer s.ctlMu.Unlock()
	s.closeRequested = true
	if s.ctlPending == 0 {
		s.proc.CloseStdin()
	}
}

// ---------------------------------------------------------------- parsing

type frame struct {
	Type            string          `json:"type"`
	Subtype         string          `json:"subtype"`
	SessionID       string          `json:"session_id"`
	Model           string          `json:"model"`
	PermissionMode  string          `json:"permissionMode"`
	Event           json.RawMessage `json:"event"`
	Message         json.RawMessage `json:"message"`
	ParentToolUseID string          `json:"parent_tool_use_id"`
	RequestID       string          `json:"request_id"`
	Request         json.RawMessage `json:"request"`
	ToolUseResult   json.RawMessage `json:"tool_use_result"`

	// result
	IsError        bool      `json:"is_error"`
	Result         string    `json:"result"`
	StopReason     string    `json:"stop_reason"`
	TerminalReason string    `json:"terminal_reason"`
	Errors         []string  `json:"errors"`
	Usage          *rawUsage `json:"usage"`
	APIError       string    `json:"api_error"` // typed kind of the API error that ended the turn
	// HTTP status of the API error that ended the turn (null on success).
	// Raw on purpose: a type surprise must not fail the whole frame.
	APIErrorStatus json.RawMessage `json:"api_error_status"`
	ResultIndex    *int            `json:"result_index"`
	// Per model, only the calls counted since the previous result frame.
	// Absent (nil) is not the same as {} (nothing counted).
	ModelUsageSince json.RawMessage `json:"model_usage_since_last_result"`
	SubagentStats   *struct {
		StartedInBackground int `json:"started_in_background"`
	} `json:"subagent_stats"`

	ToolResultMeta []struct {
		ID                 string `json:"id"`
		PermissionDecision *struct {
			Decision string `json:"decision"`
		} `json:"permission_decision"`
	} `json:"tool_result_meta"`
}

type rawUsage struct {
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
}

// modelUsage is one entry of model_usage_since_last_result (camelCase, unlike
// result.usage). The four buckets are exclusive.
type modelUsage struct {
	Input      int64 `json:"inputTokens"`
	Output     int64 `json:"outputTokens"`
	CacheRead  int64 `json:"cacheReadInputTokens"`
	CacheWrite int64 `json:"cacheCreationInputTokens"`
}

type block struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Text      string          `json:"text"`
}

func (s *session) handle(l process.Line) {
	if l.Err != nil {
		s.em.Send(drivers.Event{Kind: drivers.EventLog, Level: "warn", Text: l.Err.Error()})
		return
	}
	var f frame
	if err := json.Unmarshal(l.Data, &f); err != nil {
		s.em.Send(drivers.Event{Kind: drivers.EventLog, Level: "stdout", Text: string(l.Data)})
		return
	}
	switch f.Type {
	case "system":
		switch f.Subtype {
		case "init":
			if f.PermissionMode != "" && f.PermissionMode != "default" {
				// Fail closed: the permission hook would not see every tool call.
				s.badMode = f.PermissionMode
				s.Cancel()
			}
			s.sawInit = true
			s.sessionID = f.SessionID
			s.model = f.Model
			s.em.Send(drivers.Event{Kind: drivers.EventSession, SessionID: f.SessionID})
		case "model_refusal_no_fallback":
			// Only the main thread decides: a subagent refusing does not
			// refuse (nor poison) the session.
			if f.ParentToolUseID == "" {
				s.refusalNoFallback = true
			}
		}
	case "stream_event":
		s.handleStreamEvent(f)
	case "assistant":
		s.handleAssistant(f)
	case "user":
		s.handleToolResults(f)
	case "control_request":
		s.handleControlRequest(f)
	case "rate_limit_event":
		s.em.Send(drivers.Event{Kind: drivers.EventLog, Level: "rate_limit", Raw: append(json.RawMessage(nil), l.Data...)})
	case "result":
		ff := f
		if s.res == nil {
			s.res = &ff
		} else {
			idx := -1
			if f.ResultIndex != nil {
				idx = *f.ResultIndex
			}
			s.em.Send(drivers.Event{Kind: drivers.EventLog, Level: "warn",
				Text: fmt.Sprintf("extra result frame ignored for the outcome (result_index %d, subtype %q)", idx, f.Subtype)})
		}
		if f.SessionID != "" && s.sessionID == "" {
			s.sessionID = f.SessionID
		}
		if f.SubagentStats != nil && f.SubagentStats.StartedInBackground > 0 {
			s.markAsync("Agent")
		}
		s.addUsage(&ff)
		if u := s.usage(); u != nil {
			s.em.Send(drivers.Event{Kind: drivers.EventUsage, Usage: u})
		}
		s.em.Send(drivers.Event{Kind: drivers.EventTurnEnd, Status: f.Subtype})
	}
}

// markAsync records a tool that went to the background (first one wins).
func (s *session) markAsync(tool string) {
	if tool == "" {
		tool = "unknown tool"
	}
	if s.asyncTool == "" {
		s.asyncTool = tool
	}
	s.em.Send(drivers.Event{Kind: drivers.EventLog, Level: "warn", Text: tool + " was launched in the background"})
}

func (s *session) handleStreamEvent(f frame) {
	var ev struct {
		Type  string `json:"type"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"delta"`
		ContentBlock struct {
			Type string `json:"type"`
		} `json:"content_block"`
	}
	if json.Unmarshal(f.Event, &ev) != nil {
		return
	}
	if ev.Type == "content_block_start" && strings.HasSuffix(ev.ContentBlock.Type, "tool_use") {
		// tool_use, server_tool_use, mcp_tool_use: count it for the retry
		// decision even if the assistant frame never arrives (lesson 14).
		s.toolStreamed = true
		return
	}
	if ev.Type != "content_block_delta" {
		return
	}
	switch ev.Delta.Type {
	case "text_delta":
		s.em.Send(drivers.Event{Kind: drivers.EventText, Text: ev.Delta.Text, ParentID: s.callID(f.ParentToolUseID)})
	case "thinking_delta":
		s.em.Send(drivers.Event{Kind: drivers.EventThinking, Text: ev.Delta.Thinking, ParentID: s.callID(f.ParentToolUseID)})
	}
}

func (s *session) handleAssistant(f frame) {
	var msg struct {
		Content []block `json:"content"`
	}
	if json.Unmarshal(f.Message, &msg) != nil {
		return
	}
	for _, b := range msg.Content {
		if b.Type != "tool_use" {
			continue // text and thinking were already streamed as deltas
		}
		s.toolCalls++
		if s.toolNames == nil {
			s.toolNames = map[string]string{}
		}
		s.toolNames[b.ID] = b.Name
		s.em.Send(drivers.Event{
			Kind: drivers.EventToolStart, CallID: s.callID(b.ID), Tool: b.Name,
			Input: b.Input, ParentID: s.callID(f.ParentToolUseID),
		})
	}
}

func (s *session) handleToolResults(f frame) {
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(f.Message, &msg) != nil {
		return
	}
	var blocks []block
	if json.Unmarshal(msg.Content, &blocks) != nil {
		return // plain-string user message (e.g. replayed prompt)
	}
	// A background launch: Agent with status async_launched, Bash with a
	// backgroundTaskId (explicit or moved there after its timeout).
	var bg struct {
		Status           string `json:"status"`
		BackgroundTaskID string `json:"backgroundTaskId"`
	}
	if len(f.ToolUseResult) > 0 && json.Unmarshal(f.ToolUseResult, &bg) == nil &&
		(bg.Status == "async_launched" || bg.BackgroundTaskID != "") {
		tool := ""
		for _, b := range blocks {
			if b.Type == "tool_result" && tool == "" {
				tool = s.toolNames[b.ToolUseID]
			}
		}
		s.markAsync(tool)
	}
	denied := map[string]bool{}
	for _, m := range f.ToolResultMeta {
		if m.PermissionDecision != nil && m.PermissionDecision.Decision == "reject" {
			denied[m.ID] = true
		}
	}
	for _, b := range blocks {
		if b.Type != "tool_result" {
			continue
		}
		status := "ok"
		switch {
		case denied[b.ToolUseID]:
			status = "denied"
		case b.IsError:
			status = "error"
		}
		s.em.Send(drivers.Event{
			Kind: drivers.EventToolEnd, CallID: s.callID(b.ToolUseID), Status: status,
			Output: contentText(b.Content), ParentID: s.callID(f.ParentToolUseID),
		})
	}
}

// contentText flattens a tool_result content: a string or a list of blocks.
func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []block
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var b strings.Builder
	for _, bl := range blocks {
		if bl.Type == "text" {
			b.WriteString(bl.Text)
		}
	}
	return b.String()
}

func (s *session) handleControlRequest(f frame) {
	var req struct {
		Subtype   string          `json:"subtype"`
		ToolName  string          `json:"tool_name"`
		Input     json.RawMessage `json:"input"`
		ToolUseID string          `json:"tool_use_id"`
	}
	_ = json.Unmarshal(f.Request, &req)

	s.ctlMu.Lock()
	s.ctlPending++
	s.ctlMu.Unlock()

	go func() {
		defer s.controlReplied()
		if req.Subtype != "can_use_tool" {
			s.writeControl(f.RequestID, nil, fmt.Sprintf("unsupported control request %q", req.Subtype))
			return
		}
		callID := s.callID(req.ToolUseID)
		// Forced before the policy sees it, so the policy judges what will
		// actually run; forced again after, whatever the policy returns.
		input := forceForeground(req.Input)
		dec := s.spec.OnPermission(s.ctx, drivers.PermissionRequest{Tool: req.ToolName, Input: input, CallID: callID})
		ev := drivers.Event{Kind: drivers.EventPermission, Tool: req.ToolName, CallID: callID, Input: input, Text: dec.Reason}
		var resp map[string]any
		if dec.Allow {
			ev.Status = "allow"
			if len(dec.UpdatedInput) > 0 {
				input = forceForeground(dec.UpdatedInput)
			}
			if len(input) == 0 {
				input = json.RawMessage(`{}`)
			}
			resp = map[string]any{"behavior": "allow", "updatedInput": input}
		} else {
			ev.Status = "deny"
			reason := dec.Reason
			if reason == "" {
				reason = "denied by policy"
			}
			resp = map[string]any{"behavior": "deny", "message": reason}
		}
		s.em.Send(ev)
		s.writeControl(f.RequestID, resp, "")
	}()
}

// forceForeground rewrites run_in_background to false when the tool input
// carries it (Bash, Agent...). Background work outlives the result frame,
// after which the process group is killed: the answer would be premature.
// Inputs without the key are returned unchanged.
func forceForeground(in json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(in, &m) != nil || m == nil {
		return in
	}
	v, ok := m["run_in_background"]
	if !ok || string(v) == "false" {
		return in
	}
	m["run_in_background"] = json.RawMessage("false")
	b, err := json.Marshal(m)
	if err != nil {
		return in
	}
	return b
}

func (s *session) writeControl(requestID string, resp map[string]any, errMsg string) {
	inner := map[string]any{"request_id": requestID}
	if errMsg != "" {
		inner["subtype"] = "error"
		inner["error"] = errMsg
	} else {
		inner["subtype"] = "success"
		inner["response"] = resp
	}
	b, _ := json.Marshal(map[string]any{"type": "control_response", "response": inner})
	if err := s.proc.Write(append(b, '\n')); err != nil && !errors.Is(err, process.ErrStdinClosed) {
		s.em.Send(drivers.Event{Kind: drivers.EventLog, Level: "warn", Text: "control_response: " + err.Error()})
	}
}

func (s *session) controlReplied() {
	s.ctlMu.Lock()
	defer s.ctlMu.Unlock()
	s.ctlPending--
	if s.closeRequested && s.ctlPending == 0 {
		s.proc.CloseStdin()
	}
	select {
	case s.ctlWake <- struct{}{}:
	default: // a wake-up is already pending
	}
}

// callID rewrites provider tool ids so they are unique per run (providers
// reuse ids across sessions).
func (s *session) callID(id string) string {
	if id == "" {
		return ""
	}
	return s.nonce + "_" + id
}

// ---------------------------------------------------------------- outcome

// addUsage adds one result frame to the run total. Lesson 10: never use the
// cumulative modelUsage. model_usage_since_last_result is per model and
// incremental, so it is summed over every result frame; without it,
// result.usage (main loop only) is attributed to the init model.
func (s *session) addUsage(f *frame) {
	add := func(model string, u drivers.TokenUsage) {
		if s.usageTotal == nil {
			s.usageTotal = drivers.Usage{}
		}
		t := s.usageTotal[model]
		t.Input += u.Input
		t.Output += u.Output
		t.CacheRead += u.CacheRead
		t.CacheWrite += u.CacheWrite
		s.usageTotal[model] = t
	}
	if len(f.ModelUsageSince) > 0 && string(f.ModelUsageSince) != "null" {
		var per map[string]modelUsage
		if json.Unmarshal(f.ModelUsageSince, &per) == nil {
			if s.usageTotal == nil {
				s.usageTotal = drivers.Usage{}
			}
			for m, u := range per {
				add(m, drivers.TokenUsage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite})
			}
			return
		}
	}
	if f.Usage == nil {
		return
	}
	model := s.model
	if model == "" {
		model = s.spec.Model
	}
	if model == "" {
		model = "unknown"
	}
	u := f.Usage
	add(model, drivers.TokenUsage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite})
}

// usage returns a copy of the run total (events and Result must not share
// the map loop() keeps writing).
func (s *session) usage() drivers.Usage {
	if s.usageTotal == nil {
		return nil
	}
	out := make(drivers.Usage, len(s.usageTotal))
	for k, v := range s.usageTotal {
		out[k] = v
	}
	return out
}

func isResumeNotFound(texts ...string) bool {
	for _, t := range texts {
		// Tight match on purpose: a false positive throws away a live session.
		if strings.Contains(strings.ToLower(t), "no conversation found with session id") {
			return true
		}
	}
	return false
}

// historyPoisoned reports API errors that come back on every resume because
// the conversation history itself is invalid. Tight match on purpose: a
// false positive throws away a live conversation, so a bare
// invalid_request_error (bad model, bad effort, billing) is not enough.
func historyPoisoned(apiError string, texts ...string) bool {
	switch apiError {
	case "tool_history_mismatch":
		// tool_use/tool_result pairing rejected: re-sending fails the same way.
		return true
	case "media_removed":
		// The CLI already dropped the offending image or document and
		// leaves it out of later requests: the session is still usable.
		return false
	}
	for _, t := range texts {
		l := strings.ToLower(t)
		if !strings.Contains(l, "api error: 400") {
			continue
		}
		// Errors the CLI formats itself, e.g. "API Error: 400 orphaned
		// tool_result in conversation history."
		if strings.Contains(l, " in conversation history") {
			return true
		}
		if !strings.Contains(l, "invalid_request_error") {
			continue
		}
		for _, p := range poisonedHistoryPhrases {
			if strings.Contains(l, p) {
				return true
			}
		}
	}
	return false
}

// Phrases of API 400 invalid_request_error messages caused by content that
// stays in the history (an oversized image, broken tool pairing).
var poisonedHistoryPhrases = []string{
	"image exceeds", // "...image exceeds 5 MB maximum..."
	"image dimensions exceed",
	"`tool_use` ids were found without `tool_result` blocks",
	"unexpected `tool_use_id` found in `tool_result` blocks",
	"invalid conversation history",
}

// providerNetworkError reports a terminal error result caused by the
// provider API or the network: retrying later may succeed. Structured fields
// win over text; text patterns are anchored at the start of the CLI's own
// "API Error: ..." message, so an answer that merely talks about errors
// never matches. A 429 counts only through the structured status: the text
// of a usage limit (hours away) must not trigger quick retries.
func providerNetworkError(res *frame) bool {
	if st, ok := apiErrorStatus(res.APIErrorStatus); ok {
		return st == 429 || (st >= 500 && st <= 599)
	}
	switch res.APIError {
	case "overloaded_error", "overloaded", "server_error", "timeout_error", "connection_error":
		return true
	}
	for _, t := range append(slices.Clone(res.Errors), res.Result) {
		l := strings.ToLower(strings.TrimSpace(t))
		for _, re := range networkErrorPatterns {
			if re.MatchString(l) {
				return true
			}
		}
	}
	return false
}

// Lower-case, anchored at the start of the message.
var networkErrorPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^api error: 5\d\d\b`),             // "API Error: 529 {...overloaded_error...}", 500, 502, 503, 504
	regexp.MustCompile(`^api error: repeated 529\b`),      // repeated overload
	regexp.MustCompile(`^api error: connection error\b`),  // no connection to the API
	regexp.MustCompile(`^api error: request timed out\b`), // client-side timeout
	regexp.MustCompile(`^api error: .*\b(econnreset|econnrefused|etimedout|enotfound|eai_again)\b`),
}

// apiErrorStatus decodes api_error_status: a number (or a numeric string);
// null or absent means no status.
func apiErrorStatus(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil && n > 0 {
		return int(n), true
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		if v, err := strconv.Atoi(strings.TrimSpace(str)); err == nil && v > 0 {
			return v, true
		}
	}
	return 0, false
}

func (s *session) finish() drivers.Result {
	r := drivers.Result{
		SessionID:        s.sessionID,
		ToolCallsStarted: s.toolCalls,
		ExitCode:         s.proc.ExitCode(),
		Duration:         time.Since(s.started),
		EventsDropped:    s.em.Dropped(),
		Usage:            s.usage(),
		Resume:           drivers.ResumeNotRequested,
	}
	stderr := s.proc.StderrTail()
	resumeRejected := false
	if s.spec.ResumeSessionID != "" {
		var errs []string
		if s.res != nil {
			errs = append(errs, s.res.Errors...)
		}
		switch {
		case isResumeNotFound(append(errs, stderr)...):
			resumeRejected = true
			r.Resume = drivers.ResumeRejected
		case s.sawInit && s.sessionID != s.spec.ResumeSessionID:
			// A different id means a fresh session: the old context is gone.
			r.Resume = drivers.ResumeRejected
		case s.sawInit:
			r.Resume = drivers.ResumeAccepted
		default:
			r.Resume = drivers.ResumeUnknown
		}
	}

	fail := func(reason drivers.FailureReason, msg string, poisoned bool) drivers.Result {
		r.Status = drivers.StatusFailed
		r.FailureReason = reason
		r.Error = msg
		r.SessionPoisoned = poisoned
		r.Output = ""
		return r
	}

	switch {
	case s.badMode != "":
		return fail(drivers.FailureAgentError,
			fmt.Sprintf("claude started in permission mode %q instead of \"default\": refusing to run", s.badMode), false)
	case s.cancelled.Load():
		r.Status = drivers.StatusCancelled
		r.FailureReason = drivers.FailureCancelled
		return r
	case s.timedOut:
		r = fail(drivers.FailureAgentTimeout, "agent stopped: timeout", true)
		r.Status = drivers.StatusTimeout
		return r
	case s.res == nil:
		if resumeRejected {
			return fail(drivers.FailureResumeRejected, strings.TrimSpace(stderr), true)
		}
		// Lesson 6: a clean exit without a result frame is a failure.
		return fail(drivers.FailureAgentError,
			fmt.Sprintf("claude exited (code %d) without a result: %s", r.ExitCode, strings.TrimSpace(stderr)), false)
	}

	res := s.res
	detail := strings.Join(res.Errors, "; ")
	if detail == "" {
		detail = res.Result
	}
	switch {
	case res.TerminalReason == "prompt_too_long":
		return fail(drivers.FailureContextOverflow, "context window exhausted: "+detail, true)
	case res.StopReason == "refusal" || (s.refusalNoFallback && res.IsError):
		return fail(drivers.FailureRefused, "model refused: "+detail, true)
	case resumeRejected:
		return fail(drivers.FailureResumeRejected, detail, true)
	case (res.IsError || res.Subtype != "success") && historyPoisoned(res.APIError, append(slices.Clone(res.Errors), res.Result)...):
		return fail(drivers.FailureAgentError, "conversation history rejected by the API: "+detail, true)
	case s.asyncTool != "":
		return fail(drivers.FailureAgentError,
			s.asyncTool+" ran in the background: the run cannot wait for it, the answer would be premature", false)
	case (res.IsError || res.Subtype != "success") && providerNetworkError(res):
		r.ProviderNetworkError = true
		if s.toolCalls == 0 && !s.toolStreamed {
			return fail(drivers.FailureProviderNetwork, "provider API or network error: "+detail, false)
		}
		// Lesson 14: never retry from scratch after a tool started.
		return fail(drivers.FailureAgentError,
			"provider API or network error after a tool call started (not retryable): "+detail, false)
	case res.IsError || res.Subtype != "success":
		return fail(drivers.FailureAgentError, detail, false)
	}
	r.Status = drivers.StatusCompleted
	r.Output = res.Result
	return r
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
