//go:build unix

// Package claude drives the Claude Code CLI through its stream-json protocol:
//
//	claude -p --output-format stream-json --input-format stream-json --verbose
//	       --include-partial-messages --permission-prompt-tool stdio
//
// The prompt is sent as a "user" frame on stdin, and stdin stays open:
// permission requests arrive as control_request{subtype: can_use_tool} on
// stdout and must be answered with a control_response on stdin. The
// "result" frame decides the outcome.
//
// Facts verified against Claude Code 2.1.332 (see testdata/):
//   - system/init carries session_id and model before anything else;
//   - result.usage is per invocation, while result.modelUsage is cumulative
//     over the whole session when resuming: only result.usage is used;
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
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dursofabio/agent-daemon/drivers"
	"github.com/dursofabio/agent-daemon/drivers/process"
)

// Name is the provider id.
const Name = "claude"

// Driver drives the Claude Code CLI.
type Driver struct {
	// Binary is the path of the CLI; empty = look up "claude" in PATH.
	Binary string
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
		BriefFile:                 "CLAUDE.md",
		MinVersion:                "2.1.332", // the version the transcripts were recorded with
	}
}

// Start launches the CLI and sends the prompt.
func (d *Driver) Start(ctx context.Context, spec drivers.RunSpec) (drivers.Session, error) {
	bin := d.Binary
	if bin == "" {
		p, err := exec.LookPath("claude")
		if err != nil {
			return nil, fmt.Errorf("claude: CLI not found: %w", err)
		}
		bin = p
	}
	args, err := buildArgs(spec)
	if err != nil {
		return nil, err
	}
	proc, err := process.Start(process.Spec{
		Path: bin,
		Args: args,
		Dir:  spec.Workdir,
		Env:  buildEnv(os.Environ(), spec.Env),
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
}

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

func buildEnv(parent []string, extra map[string]string) []string {
	out := make([]string, 0, len(parent)+len(extra))
	for _, kv := range parent {
		k, _, _ := strings.Cut(kv, "=")
		if deniedEnv[k] || strings.HasPrefix(k, "CLAUDECODE_") {
			continue
		}
		if _, overridden := extra[k]; overridden {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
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

	// parse state, owned by loop()
	sawInit           bool
	sessionID         string
	model             string
	res               *frame
	toolCalls         int
	refusalNoFallback bool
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
			if idle != nil {
				idle.Reset(s.spec.Limits.IdleTimeout)
			}
			hadResult := s.res != nil
			s.handle(l)
			if !hadResult && s.res != nil {
				s.closeStdinAfterControls()
				exitC = time.After(s.d.exitGrace())
			}
		case <-idleC:
			s.timedOut = true
			idleC = nil
			stop()
		case <-hardC:
			s.timedOut = true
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
	// Stdout is closed: the leader is gone. Clean up anything it left behind
	// (background shells, MCP servers) so no process outlives the session.
	s.proc.Stop(s.d.stopGrace())
	s.result = s.finish()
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

	// result
	IsError        bool      `json:"is_error"`
	Result         string    `json:"result"`
	StopReason     string    `json:"stop_reason"`
	TerminalReason string    `json:"terminal_reason"`
	Errors         []string  `json:"errors"`
	Usage          *rawUsage `json:"usage"`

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
			s.refusalNoFallback = true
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
		s.res = &ff
		if f.SessionID != "" && s.sessionID == "" {
			s.sessionID = f.SessionID
		}
		if u := s.usage(); u != nil {
			s.em.Send(drivers.Event{Kind: drivers.EventUsage, Usage: u})
		}
		s.em.Send(drivers.Event{Kind: drivers.EventTurnEnd, Status: f.Subtype})
	}
}

func (s *session) handleStreamEvent(f frame) {
	var ev struct {
		Type  string `json:"type"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"delta"`
	}
	if json.Unmarshal(f.Event, &ev) != nil || ev.Type != "content_block_delta" {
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
		dec := s.spec.OnPermission(s.ctx, drivers.PermissionRequest{Tool: req.ToolName, Input: req.Input, CallID: callID})
		ev := drivers.Event{Kind: drivers.EventPermission, Tool: req.ToolName, CallID: callID, Input: req.Input, Text: dec.Reason}
		var resp map[string]any
		if dec.Allow {
			ev.Status = "allow"
			input := dec.UpdatedInput
			if len(input) == 0 {
				input = req.Input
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

func (s *session) usage() drivers.Usage {
	if s.res == nil || s.res.Usage == nil {
		return nil
	}
	model := s.model
	if model == "" {
		model = s.spec.Model
	}
	if model == "" {
		model = "unknown"
	}
	u := s.res.Usage
	return drivers.Usage{model: {Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite}}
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
