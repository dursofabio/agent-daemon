//go:build unix

package claude

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/drivers"
)

const (
	tPlain         = "testdata/claude-2.1.332-plain.jsonl"
	tTools         = "testdata/claude-2.1.332-tools.jsonl"
	tDeny          = "testdata/claude-2.1.332-deny.jsonl"
	tResume        = "testdata/claude-2.1.332-resume.jsonl"
	tResumeMissing = "testdata/claude-2.1.332-resume-missing.jsonl"
	plainSessionID = "d9c66562-902d-484e-966f-bb5b7f26c4cb"
)

type fakeRun struct {
	dir      string
	argsLog  string
	stdinLog string
}

func (f fakeRun) args(t *testing.T) []string {
	b, err := os.ReadFile(f.argsLog)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(string(b), "\n")
}

func (f fakeRun) stdin(t *testing.T) []map[string]any {
	b, err := os.ReadFile(f.stdinLog)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("stdin line %q: %v", l, err)
		}
		out = append(out, m)
	}
	return out
}

// start runs the fake CLI on a transcript.
func start(t *testing.T, transcript, mode string, exit int, spec drivers.RunSpec, d *Driver) (drivers.Session, fakeRun) {
	t.Helper()
	dir := t.TempDir()
	abs, err := filepath.Abs(transcript)
	if err != nil {
		t.Fatal(err)
	}
	f := fakeRun{dir: dir, argsLog: filepath.Join(dir, "args"), stdinLog: filepath.Join(dir, "stdin")}
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	spec.Env["AGENTD_FAKE_CLAUDE"] = "1"
	spec.Env["AGENTD_FAKE_TRANSCRIPT"] = abs
	spec.Env["AGENTD_FAKE_MODE"] = mode
	spec.Env["AGENTD_FAKE_EXIT"] = strconv.Itoa(exit)
	spec.Env["AGENTD_FAKE_ARGS_LOG"] = f.argsLog
	spec.Env["AGENTD_FAKE_STDIN_LOG"] = f.stdinLog
	spec.Env["AGENTD_FAKE_PID"] = filepath.Join(dir, "pid")
	if spec.Workdir == "" {
		spec.Workdir = dir
	}
	if spec.Prompt == "" {
		spec.Prompt = "prompt di prova"
	}
	if d == nil {
		d = &Driver{}
	}
	if d.Binary == "" && d.Resolver == nil {
		d.Binary = os.Args[0]
	}
	s, err := d.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return s, f
}

// drain collects all events, then waits for the result.
func drain(t *testing.T, s drivers.Session) ([]drivers.Event, drivers.Result) {
	t.Helper()
	var evs []drivers.Event
	done := make(chan struct{})
	go func() {
		for ev := range s.Events() {
			evs = append(evs, ev)
		}
		close(done)
	}()
	res := waitTimeout(t, s, 15*time.Second)
	<-done
	return evs, res
}

func waitTimeout(t *testing.T, s drivers.Session, d time.Duration) drivers.Result {
	t.Helper()
	ch := make(chan drivers.Result, 1)
	go func() { ch <- s.Wait() }()
	select {
	case r := <-ch:
		return r
	case <-time.After(d):
		t.Fatal("Wait did not return")
		return drivers.Result{}
	}
}

// synth copies a transcript, rewriting the result frame.
func synth(t *testing.T, src string, edit func(result map[string]any)) string {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		_ = json.Unmarshal([]byte(l), &m)
		if m["type"] == "result" {
			edit(m)
			nb, _ := json.Marshal(m)
			l = string(nb)
		}
		out = append(out, l)
	}
	p := filepath.Join(t.TempDir(), "synth.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(out, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func kinds(evs []drivers.Event, k drivers.EventKind) []drivers.Event {
	var out []drivers.Event
	for _, e := range evs {
		if e.Kind == k {
			out = append(out, e)
		}
	}
	return out
}

func allowAll(mu *sync.Mutex, seen *[]drivers.PermissionRequest) drivers.PermissionFunc {
	return func(_ context.Context, r drivers.PermissionRequest) drivers.PermissionDecision {
		mu.Lock()
		*seen = append(*seen, r)
		mu.Unlock()
		return drivers.PermissionDecision{Allow: true}
	}
}

// ---------------------------------------------------------------- tests

func TestPlainRunCompletes(t *testing.T) {
	s, f := start(t, tPlain, "", 0, drivers.RunSpec{Prompt: "Rispondi OK", Model: "haiku"}, nil)
	evs, r := drain(t, s)

	if r.Status != drivers.StatusCompleted || r.Output != "OK" {
		t.Fatalf("result %+v", r)
	}
	if r.SessionID != plainSessionID || r.Resume != drivers.ResumeNotRequested {
		t.Fatalf("session %q resume %q", r.SessionID, r.Resume)
	}
	want := drivers.TokenUsage{Input: 2, Output: 4, CacheRead: 12330, CacheWrite: 13969}
	if r.Usage["claude-haiku-5-5"] != want {
		t.Fatalf("usage %+v", r.Usage)
	}
	if ss := kinds(evs, drivers.EventSession); len(ss) != 1 || ss[0].SessionID != plainSessionID {
		t.Fatalf("session events %+v", ss)
	}
	var text strings.Builder
	for _, e := range kinds(evs, drivers.EventText) {
		text.WriteString(e.Text)
	}
	if text.String() != "OK" {
		t.Fatalf("streamed text %q", text.String())
	}

	args := strings.Join(f.args(t), " ")
	for _, must := range []string{"--input-format stream-json", "--permission-prompt-tool stdio", "--permission-mode default",
		"--strict-mcp-config", "--disallowedTools AskUserQuestion", "--model haiku"} {
		if !strings.Contains(args, must) {
			t.Errorf("args missing %q: %s", must, args)
		}
	}
	if strings.Contains(args, "bypassPermissions") {
		t.Error("must never bypass permissions")
	}
	in := f.stdin(t)
	msg, _ := in[0]["message"].(map[string]any)
	content, _ := msg["content"].([]any)
	first, _ := content[0].(map[string]any)
	if in[0]["type"] != "user" || first["text"] != "Rispondi OK" {
		t.Fatalf("first stdin frame %v", in[0])
	}
}

func TestPermissionsAreAskedAndAnswered(t *testing.T) {
	var mu sync.Mutex
	var seen []drivers.PermissionRequest
	s, f := start(t, tTools, "", 0, drivers.RunSpec{OnPermission: allowAll(&mu, &seen)}, nil)
	evs, r := drain(t, s)

	if r.Status != drivers.StatusCompleted || r.Output != "FATTO" || r.ToolCallsStarted != 2 {
		t.Fatalf("result %+v", r)
	}
	if len(seen) != 2 || seen[0].Tool != "Bash" || seen[1].Tool != "Write" {
		t.Fatalf("permission requests %+v", seen)
	}
	var replies []map[string]any
	for _, m := range f.stdin(t) {
		if m["type"] == "control_response" {
			replies = append(replies, m["response"].(map[string]any))
		}
	}
	if len(replies) != 2 {
		t.Fatalf("replies %v", replies)
	}
	inner := replies[0]["response"].(map[string]any)
	if replies[0]["request_id"] != "e1ebc28b-3f9e-4544-b979-e74d5276ae8e" || inner["behavior"] != "allow" || inner["updatedInput"] == nil {
		t.Fatalf("reply %v", replies[0])
	}
	starts, ends := kinds(evs, drivers.EventToolStart), kinds(evs, drivers.EventToolEnd)
	if len(starts) != 2 || len(ends) != 2 || starts[0].CallID != ends[0].CallID || ends[0].Status != "ok" {
		t.Fatalf("tool events %+v / %+v", starts, ends)
	}
	if !strings.Contains(ends[0].Output, "4217") {
		t.Fatalf("tool output %q", ends[0].Output)
	}
	if p := kinds(evs, drivers.EventPermission); len(p) != 2 || p[0].Status != "allow" || p[0].CallID != starts[0].CallID {
		t.Fatalf("permission events %+v", p)
	}
}

// No policy configured -> deny with a reason, never a silent stall.
func TestNoPolicyDeniesWithReason(t *testing.T) {
	s, f := start(t, tDeny, "", 0, drivers.RunSpec{}, nil)
	evs, r := drain(t, s)
	if r.Status != drivers.StatusCompleted || r.Output != "NEGATO" {
		t.Fatalf("result %+v", r)
	}
	for _, m := range f.stdin(t) {
		if m["type"] == "control_response" {
			inner := m["response"].(map[string]any)["response"].(map[string]any)
			if inner["behavior"] != "deny" || inner["message"] != "no permission policy configured" {
				t.Fatalf("reply %v", inner)
			}
		}
	}
	if ends := kinds(evs, drivers.EventToolEnd); len(ends) != 1 || ends[0].Status != "denied" {
		t.Fatalf("tool end %+v", ends)
	}
}

// Lesson 10: on resume, modelUsage is cumulative over the session; the run
// must report only its own tokens (2/4, not 4/8).
func TestResumeUsageIsPerRun(t *testing.T) {
	s, _ := start(t, tResume, "", 0, drivers.RunSpec{ResumeSessionID: plainSessionID}, nil)
	_, r := drain(t, s)
	if r.Status != drivers.StatusCompleted || r.Resume != drivers.ResumeAccepted {
		t.Fatalf("result %+v", r)
	}
	if u := r.Usage["claude-haiku-5-5"]; u.Input != 2 || u.Output != 4 {
		t.Fatalf("usage %+v", u)
	}
}

func TestResumeMissingIsRejected(t *testing.T) {
	s, _ := start(t, tResumeMissing, "", 1, drivers.RunSpec{ResumeSessionID: "00000000-0000-4000-8000-000000000000"}, nil)
	_, r := drain(t, s)
	if r.Status != drivers.StatusFailed || r.FailureReason != drivers.FailureResumeRejected ||
		r.Resume != drivers.ResumeRejected || !r.SessionPoisoned || r.Output != "" {
		t.Fatalf("result %+v", r)
	}
}

// Lesson 8: a resume answered with a different session id is a rejected resume.
func TestResumeWithDifferentSessionIDIsRejected(t *testing.T) {
	s, _ := start(t, tPlain, "", 0, drivers.RunSpec{ResumeSessionID: "another-session"}, nil)
	_, r := drain(t, s)
	if r.Resume != drivers.ResumeRejected || r.SessionID != plainSessionID {
		t.Fatalf("result %+v", r)
	}
}

// Lesson 6: a clean exit without a result frame is a failure.
func TestExitWithoutResultIsFailure(t *testing.T) {
	s, _ := start(t, tPlain, "noresult", 0, drivers.RunSpec{}, nil)
	_, r := drain(t, s)
	if r.Status != drivers.StatusFailed || r.FailureReason != drivers.FailureAgentError || r.Output != "" {
		t.Fatalf("result %+v", r)
	}
}

// Lesson 7: an error result never leaks its text as the final answer.
func TestErrorResultHasEmptyOutput(t *testing.T) {
	p := synth(t, tPlain, func(m map[string]any) {
		m["is_error"] = true
		m["subtype"] = "error_during_execution"
		m["result"] = "testo parziale"
	})
	s, _ := start(t, p, "", 1, drivers.RunSpec{}, nil)
	_, r := drain(t, s)
	if r.Status != drivers.StatusFailed || r.FailureReason != drivers.FailureAgentError || r.Output != "" || r.SessionPoisoned {
		t.Fatalf("result %+v", r)
	}
}

// Lesson 9: refusal and context overflow poison the session.
func TestPoisonedSessions(t *testing.T) {
	cases := map[drivers.FailureReason]func(map[string]any){
		drivers.FailureRefused: func(m map[string]any) { m["stop_reason"] = "refusal" },
		drivers.FailureContextOverflow: func(m map[string]any) {
			m["is_error"] = true
			m["terminal_reason"] = "prompt_too_long"
		},
	}
	for want, edit := range cases {
		t.Run(string(want), func(t *testing.T) {
			s, _ := start(t, synth(t, tPlain, edit), "", 0, drivers.RunSpec{}, nil)
			_, r := drain(t, s)
			if r.FailureReason != want || !r.SessionPoisoned || r.Output != "" {
				t.Fatalf("result %+v", r)
			}
		})
	}
}

// Lesson 15: the same provider tool id gets a different call id in each run.
func TestCallIDsAreUniquePerRun(t *testing.T) {
	ids := map[string]bool{}
	for i := 0; i < 2; i++ {
		var mu sync.Mutex
		var seen []drivers.PermissionRequest
		s, _ := start(t, tTools, "", 0, drivers.RunSpec{OnPermission: allowAll(&mu, &seen)}, nil)
		evs, _ := drain(t, s)
		first := kinds(evs, drivers.EventToolStart)[0].CallID
		if !strings.HasSuffix(first, "toolu_01M1PqPhFAowNs5NPCuyES7d") {
			t.Fatalf("call id %q", first)
		}
		ids[first] = true
	}
	if len(ids) != 2 {
		t.Fatalf("call ids not unique across runs: %v", ids)
	}
}

// Wait must not depend on anybody reading Events.
func TestWaitWithoutReadingEvents(t *testing.T) {
	var mu sync.Mutex
	var seen []drivers.PermissionRequest
	s, _ := start(t, tTools, "", 0, drivers.RunSpec{OnPermission: allowAll(&mu, &seen), EventBuffer: 1}, nil)
	r := waitTimeout(t, s, 15*time.Second)
	if r.Status != drivers.StatusCompleted || r.EventsDropped == 0 {
		t.Fatalf("result %+v", r)
	}
}

// Cancel kills the whole process group, grandchildren included.
func TestCancelKillsProcessGroup(t *testing.T) {
	s, f := start(t, tPlain, "spawn", 0, drivers.RunSpec{}, &Driver{StopGrace: 300 * time.Millisecond})
	pidFile := filepath.Join(f.dir, "pid")
	var pid int
	for deadline := time.Now().Add(10 * time.Second); pid == 0; {
		if b, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if time.Now().After(deadline) {
			t.Fatal("grandchild never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.Cancel()
	_, r := drain(t, s)
	if r.Status != drivers.StatusCancelled || r.FailureReason != drivers.FailureCancelled || r.Output != "" {
		t.Fatalf("result %+v", r)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("grandchild %d survived", pid)
	}
}

func TestIdleTimeout(t *testing.T) {
	s, _ := start(t, tPlain, "stall", 0, drivers.RunSpec{Limits: drivers.Limits{IdleTimeout: 300 * time.Millisecond}},
		&Driver{StopGrace: 300 * time.Millisecond})
	_, r := drain(t, s)
	if r.Status != drivers.StatusTimeout || r.FailureReason != drivers.FailureAgentTimeout || !r.SessionPoisoned {
		t.Fatalf("result %+v", r)
	}
}

// A CLI that lingers after its result is stopped; the run still completes.
func TestLingerAfterResultStillCompletes(t *testing.T) {
	s, _ := start(t, tPlain, "linger", 0, drivers.RunSpec{},
		&Driver{StopGrace: 300 * time.Millisecond, ExitGrace: 300 * time.Millisecond})
	_, r := drain(t, s)
	if r.Status != drivers.StatusCompleted || r.Output != "OK" {
		t.Fatalf("result %+v", r)
	}
}

func TestContextCancelCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	d := &Driver{Binary: os.Args[0], StopGrace: 300 * time.Millisecond}
	abs, _ := filepath.Abs(tPlain)
	s, err := d.Start(ctx, drivers.RunSpec{Workdir: t.TempDir(), Prompt: "x", Env: map[string]string{
		"AGENTD_FAKE_CLAUDE": "1", "AGENTD_FAKE_TRANSCRIPT": abs, "AGENTD_FAKE_MODE": "stall",
	}})
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(200*time.Millisecond, cancel)
	_, r := drain(t, s)
	if r.Status != drivers.StatusCancelled {
		t.Fatalf("result %+v", r)
	}
}

func TestManagedArgsAreRejected(t *testing.T) {
	for _, a := range []string{"--permission-mode=bypassPermissions", "--dangerously-skip-permissions", "--resume", "--mcp-config",
		"--allowedTools", "--settings", "--setting-sources=user", "--add-dir"} {
		if _, err := buildArgs(drivers.RunSpec{ExtraArgs: []string{a}}); err == nil {
			t.Errorf("%s accepted", a)
		}
	}
	if _, err := buildArgs(drivers.RunSpec{ExtraArgs: []string{"--append-system-prompt", "x"}}); err != nil {
		t.Error(err)
	}
}

func TestEnvFilter(t *testing.T) {
	env := buildEnv([]string{
		"PATH=/bin", "CLAUDECODE=1", "CLAUDECODE_X=1", "CLAUDE_CODE_SESSION_ID=abc",
		"CLAUDE_CODE_USE_BEDROCK=1", "FOO=old",
	}, map[string]string{"FOO": "new"})
	got := strings.Join(env, " ")
	for _, keep := range []string{"PATH=/bin", "CLAUDE_CODE_USE_BEDROCK=1", "FOO=new"} {
		if !strings.Contains(got, keep) {
			t.Errorf("missing %s in %s", keep, got)
		}
	}
	for _, drop := range []string{"CLAUDECODE=", "CLAUDECODE_X", "CLAUDE_CODE_SESSION_ID", "FOO=old"} {
		if strings.Contains(got, drop) {
			t.Errorf("leaked %s in %s", drop, got)
		}
	}
}

func TestRegistered(t *testing.T) {
	if d, ok := drivers.Get(Name); !ok || d.Name() != "claude" {
		t.Fatal("claude driver not registered")
	}
}

// If the CLI does not start in "default" permission mode the hook would miss
// tool calls: the driver refuses to run.
func TestNonDefaultPermissionModeFailsClosed(t *testing.T) {
	b, err := os.ReadFile(tPlain)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "mode.jsonl")
	_ = os.WriteFile(p, []byte(strings.Replace(string(b), `"permissionMode": "default"`, `"permissionMode": "acceptEdits"`, 1)), 0o600)
	s, _ := start(t, p, "linger", 0, drivers.RunSpec{}, &Driver{StopGrace: 300 * time.Millisecond})
	_, r := drain(t, s)
	if r.Status != drivers.StatusFailed || !strings.Contains(r.Error, "acceptEdits") || r.Output != "" {
		t.Fatalf("result %+v", r)
	}
}

func TestMCPConfigFileIsPassedByPath(t *testing.T) {
	const inline = `{"mcpServers":{"app":{"headers":{"Authorization":"Bearer secret"}}}}`
	for _, tc := range []struct {
		name string
		spec drivers.RunSpec
		want string
	}{
		{"file", drivers.RunSpec{MCPConfigFile: "/run/mcp.json"}, "/run/mcp.json"},
		{"file wins over inline", drivers.RunSpec{MCPConfigFile: "/run/mcp.json", MCPConfig: []byte(inline)}, "/run/mcp.json"},
		{"inline", drivers.RunSpec{MCPConfig: []byte(inline)}, inline},
		{"none", drivers.RunSpec{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := buildArgs(tc.spec)
			if err != nil {
				t.Fatal(err)
			}
			got, n := "", 0
			for i, a := range args {
				if a == "--mcp-config" {
					n++
					got = args[i+1]
				}
			}
			if got != tc.want || (tc.want != "" && n != 1) {
				t.Fatalf("--mcp-config = %q (x%d), want %q: %v", got, n, tc.want, args)
			}
			if !slices.Contains(args, "--strict-mcp-config") {
				t.Fatalf("--strict-mcp-config missing: %v", args)
			}
			if tc.spec.MCPConfigFile != "" && strings.Contains(strings.Join(args, " "), "secret") {
				t.Fatalf("inline secret leaked into argv: %v", args)
			}
		})
	}
}

// synthLines copies a transcript, letting edit rewrite the whole frame list.
func synthLines(t *testing.T, src string, edit func(frames []map[string]any) []map[string]any) string {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	var frames []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		frames = append(frames, m)
	}
	var out []string
	for _, m := range edit(frames) {
		nb, _ := json.Marshal(m)
		out = append(out, string(nb))
	}
	p := filepath.Join(t.TempDir(), "synth.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(out, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// insertBefore puts extra frames just before the first frame of type typ.
func insertBefore(frames []map[string]any, typ string, extra ...map[string]any) []map[string]any {
	for i, f := range frames {
		if f["type"] == typ {
			return append(append(slices.Clone(frames[:i]), extra...), frames[i:]...)
		}
	}
	return append(frames, extra...)
}

func controlReplies(t *testing.T, f fakeRun) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, m := range f.stdin(t) {
		if m["type"] == "control_response" {
			out = append(out, m["response"].(map[string]any)["response"].(map[string]any))
		}
	}
	return out
}

// A permission decision can take longer than the idle timeout (a human, a
// slow server): the CLI prints nothing meanwhile, and that is not idleness.
func TestIdleTimerPausedWhilePermissionPending(t *testing.T) {
	slow := func(context.Context, drivers.PermissionRequest) drivers.PermissionDecision {
		time.Sleep(700 * time.Millisecond)
		return drivers.PermissionDecision{Allow: true}
	}
	s, _ := start(t, tTools, "", 0, drivers.RunSpec{OnPermission: slow,
		Limits: drivers.Limits{IdleTimeout: 250 * time.Millisecond}}, &Driver{StopGrace: 300 * time.Millisecond})
	_, r := drain(t, s)
	if r.Status != drivers.StatusCompleted || r.Output != "FATTO" {
		t.Fatalf("result %+v", r)
	}
}

// Once the reply is written the idle timer runs again: a CLI that then goes
// silent still times out.
func TestIdleTimerResumesAfterPermissionReply(t *testing.T) {
	slow := func(context.Context, drivers.PermissionRequest) drivers.PermissionDecision {
		time.Sleep(500 * time.Millisecond)
		return drivers.PermissionDecision{Allow: true}
	}
	s, _ := start(t, tTools, "stall", 0, drivers.RunSpec{OnPermission: slow,
		Limits: drivers.Limits{IdleTimeout: 250 * time.Millisecond}}, &Driver{StopGrace: 300 * time.Millisecond})
	_, r := drain(t, s)
	if r.Status != drivers.StatusTimeout || r.FailureReason != drivers.FailureAgentTimeout {
		t.Fatalf("result %+v", r)
	}
}

func TestForceForeground(t *testing.T) {
	for in, want := range map[string]string{
		`{"command":"make","run_in_background":true}`:  `{"command":"make","run_in_background":false}`,
		`{"command":"make","run_in_background":false}`: `{"command":"make","run_in_background":false}`,
		`{"command":"make"}`:                           `{"command":"make"}`, // no key added
		`not json`:                                     `not json`,
	} {
		got := string(forceForeground(json.RawMessage(in)))
		if got != want {
			t.Errorf("forceForeground(%s) = %s, want %s", in, got, want)
		}
	}
}

// Background tools are forced to the foreground before the policy sees the
// input, and again after, even if the policy asks for the background.
func TestPermissionForcesForeground(t *testing.T) {
	p := synthLines(t, tTools, func(frames []map[string]any) []map[string]any {
		for _, f := range frames {
			if f["type"] == "control_request" {
				f["request"].(map[string]any)["input"].(map[string]any)["run_in_background"] = true
			}
		}
		return frames
	})
	var mu sync.Mutex
	var seen []string
	policy := func(_ context.Context, r drivers.PermissionRequest) drivers.PermissionDecision {
		mu.Lock()
		seen = append(seen, string(r.Input))
		mu.Unlock()
		// a policy that tries to put the tool back in the background
		var m map[string]any
		_ = json.Unmarshal(r.Input, &m)
		m["run_in_background"] = true
		b, _ := json.Marshal(m)
		return drivers.PermissionDecision{Allow: true, UpdatedInput: b}
	}
	s, f := start(t, p, "", 0, drivers.RunSpec{OnPermission: policy}, nil)
	_, r := drain(t, s)
	if r.Status != drivers.StatusCompleted {
		t.Fatalf("result %+v", r)
	}
	for _, in := range seen {
		if !strings.Contains(in, `"run_in_background":false`) {
			t.Errorf("policy saw %s", in)
		}
	}
	replies := controlReplies(t, f)
	if len(replies) != 2 {
		t.Fatalf("replies %v", replies)
	}
	for _, rep := range replies {
		if in := rep["updatedInput"].(map[string]any); in["run_in_background"] != false {
			t.Errorf("reply input %v", in)
		}
	}
}

// A tool that went to the background anyway fails the run: the result frame
// would carry a premature answer and the group is killed right after it.
func TestBackgroundToolFailsRun(t *testing.T) {
	cases := map[string]func(frames []map[string]any){
		"bash backgroundTaskId": func(frames []map[string]any) {
			for _, f := range frames {
				if f["type"] == "user" {
					f["tool_use_result"].(map[string]any)["backgroundTaskId"] = "b1"
					return
				}
			}
		},
		"agent async_launched": func(frames []map[string]any) {
			for _, f := range frames {
				if f["type"] == "user" {
					f["tool_use_result"] = map[string]any{"status": "async_launched", "agentId": "a1", "isAsync": true}
					return
				}
			}
		},
		"subagent_stats": func(frames []map[string]any) {
			for _, f := range frames {
				if f["type"] == "result" {
					f["subagent_stats"].(map[string]any)["started_in_background"] = 1
				}
			}
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			p := synthLines(t, tTools, func(frames []map[string]any) []map[string]any { edit(frames); return frames })
			var mu sync.Mutex
			var seen []drivers.PermissionRequest
			s, _ := start(t, p, "", 0, drivers.RunSpec{OnPermission: allowAll(&mu, &seen)}, nil)
			_, r := drain(t, s)
			if r.Status != drivers.StatusFailed || r.FailureReason != drivers.FailureAgentError ||
				r.Output != "" || !strings.Contains(r.Error, "background") || r.SessionPoisoned {
				t.Fatalf("result %+v", r)
			}
		})
	}
}

// Several result frames: the first decides status and output, usage is the
// sum of model_usage_since_last_result over all of them.
func TestFirstResultDecidesAndUsageSums(t *testing.T) {
	p := synthLines(t, tPlain, func(frames []map[string]any) []map[string]any {
		var first map[string]any
		for _, f := range frames {
			if f["type"] == "result" {
				first = f
			}
		}
		b, _ := json.Marshal(first)
		var second map[string]any
		_ = json.Unmarshal(b, &second)
		second["result_index"] = 1
		second["is_error"] = true
		second["subtype"] = "error_during_execution"
		second["result"] = "risultato tardivo"
		second["model_usage_since_last_result"] = map[string]any{
			"claude-haiku-5-5": map[string]any{"inputTokens": 1, "outputTokens": 10, "cacheReadInputTokens": 100, "cacheCreationInputTokens": 0},
		}
		return append(frames, second)
	})
	s, _ := start(t, p, "", 0, drivers.RunSpec{}, nil)
	evs, r := drain(t, s)
	if r.Status != drivers.StatusCompleted || r.Output != "OK" {
		t.Fatalf("result %+v", r)
	}
	want := drivers.TokenUsage{Input: 3, Output: 14, CacheRead: 12430, CacheWrite: 13969}
	if r.Usage["claude-haiku-5-5"] != want || len(r.Usage) != 1 {
		t.Fatalf("usage %+v", r.Usage)
	}
	if ends := kinds(evs, drivers.EventTurnEnd); len(ends) != 2 {
		t.Fatalf("turn ends %+v", ends)
	}
}

// model_usage_since_last_result is per model: a run that used two models
// reports both, not everything under the init model. Without the field the
// driver falls back to result.usage; an empty {} means nothing was counted.
func TestUsagePerModel(t *testing.T) {
	cases := []struct {
		name string
		edit func(m map[string]any)
		want drivers.Usage
	}{
		{"two models", func(m map[string]any) {
			m["model_usage_since_last_result"] = map[string]any{
				"claude-haiku-5-5":  map[string]any{"inputTokens": 2, "outputTokens": 4, "cacheReadInputTokens": 5, "cacheCreationInputTokens": 6},
				"claude-sonnet-5-5": map[string]any{"inputTokens": 7, "outputTokens": 8, "cacheReadInputTokens": 9, "cacheCreationInputTokens": 10},
			}
		}, drivers.Usage{
			"claude-haiku-5-5":  {Input: 2, Output: 4, CacheRead: 5, CacheWrite: 6},
			"claude-sonnet-5-5": {Input: 7, Output: 8, CacheRead: 9, CacheWrite: 10},
		}},
		{"absent falls back to usage", func(m map[string]any) { delete(m, "model_usage_since_last_result") },
			drivers.Usage{"claude-haiku-5-5": {Input: 2, Output: 4, CacheRead: 12330, CacheWrite: 13969}}},
		{"empty means nothing counted", func(m map[string]any) { m["model_usage_since_last_result"] = map[string]any{} },
			drivers.Usage{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := start(t, synth(t, tPlain, tc.edit), "", 0, drivers.RunSpec{}, nil)
			_, r := drain(t, s)
			if r.Status != drivers.StatusCompleted || len(r.Usage) != len(tc.want) {
				t.Fatalf("result %+v", r)
			}
			for k, v := range tc.want {
				if r.Usage[k] != v {
					t.Fatalf("usage %+v, want %+v", r.Usage, tc.want)
				}
			}
		})
	}
}

// Only the main thread decides a refusal: a subagent that refuses does not
// refuse nor poison the session.
func TestSubagentRefusalDoesNotPoison(t *testing.T) {
	for _, tc := range []struct {
		parent any
		want   drivers.FailureReason
		poison bool
	}{
		{"toolu_subagent", drivers.FailureAgentError, false},
		{nil, drivers.FailureRefused, true},
	} {
		p := synthLines(t, tPlain, func(frames []map[string]any) []map[string]any {
			for _, f := range frames {
				if f["type"] == "result" {
					f["is_error"] = true
					f["subtype"] = "error_during_execution"
				}
			}
			return insertBefore(frames, "result", map[string]any{
				"type": "system", "subtype": "model_refusal_no_fallback", "original_model": "claude-haiku-5-5",
				"request_id": nil, "content": "", "parent_tool_use_id": tc.parent, "session_id": plainSessionID,
			})
		})
		s, _ := start(t, p, "", 1, drivers.RunSpec{}, nil)
		_, r := drain(t, s)
		if r.FailureReason != tc.want || r.SessionPoisoned != tc.poison {
			t.Errorf("parent %v: result %+v", tc.parent, r)
		}
	}
}

func TestHistoryPoisoned(t *testing.T) {
	const imgErr = `API Error: 400 {"type":"error","error":{"type":"invalid_request_error","message":"messages.3.content.1.image.source.base64: image exceeds 5 MB maximum: 6291456 bytes > 5242880 bytes"}}`
	cases := []struct {
		apiError string
		text     string
		want     bool
	}{
		{"tool_history_mismatch", "", true},
		{"", imgErr, true},
		{"", `API Error: 400 {"type":"error","error":{"type":"invalid_request_error","message":"messages.4: ` +
			"`tool_use` ids were found without `tool_result` blocks immediately after: toolu_01\"}}", true},
		{"", "API Error: 400 orphaned tool_result in conversation history.", true},
		{"", `API Error: 400 {"type":"error","error":{"type":"invalid_request_error","message":"invalid conversation history"}}`, true},
		// the CLI already removed the media: the session is still usable
		{"media_removed", imgErr, false},
		// a bare invalid_request_error says nothing about the history
		{"", `API Error: 400 {"type":"error","error":{"type":"invalid_request_error","message":"model: claude-x not found"}}`, false},
		{"", `API Error: 400 {"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low"}}`, false},
		// not a 400
		{"", `API Error: 500 {"type":"error","error":{"type":"api_error","message":"image exceeds"}}`, false},
		{"", "image exceeds 5 MB maximum", false},
	}
	for _, tc := range cases {
		if got := historyPoisoned(tc.apiError, tc.text); got != tc.want {
			t.Errorf("historyPoisoned(%q, %q) = %v, want %v", tc.apiError, tc.text, got, tc.want)
		}
	}
}

// An invalid history comes back on every resume: the session is poisoned.
// The same text in a successful answer means nothing.
func TestInvalidHistoryPoisonsSession(t *testing.T) {
	bad := synth(t, tPlain, func(m map[string]any) {
		m["is_error"] = true
		m["subtype"] = "success"
		m["api_error"] = "tool_history_mismatch"
		m["result"] = "API Error: 400 duplicate tool_use ID in conversation history."
	})
	s, _ := start(t, bad, "", 1, drivers.RunSpec{}, nil)
	_, r := drain(t, s)
	if r.Status != drivers.StatusFailed || r.FailureReason != drivers.FailureAgentError || !r.SessionPoisoned || r.Output != "" {
		t.Fatalf("result %+v", r)
	}

	ok := synth(t, tPlain, func(m map[string]any) {
		m["result"] = "API Error: 400 orphaned tool_result in conversation history."
	})
	s, _ = start(t, ok, "", 0, drivers.RunSpec{}, nil)
	_, r = drain(t, s)
	if r.Status != drivers.StatusCompleted || r.SessionPoisoned {
		t.Fatalf("result %+v", r)
	}
}

// The daemon's own variables never reach the agent, unless passed on purpose
// through RunSpec.Env.
func TestDaemonEnvIsNotInherited(t *testing.T) {
	env := buildEnv([]string{
		"PATH=/bin", "ARP_DEVICE_TOKEN=device-secret", "AGENTD_X=1", "ARP_RUN_TOKEN=stale",
		"CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=0",
	}, map[string]string{"ARP_RUN_TOKEN": "run-token", "AGENTD_FAKE_MODE": "x", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS": "0"})
	got := strings.Join(env, " ")
	for _, keep := range []string{"PATH=/bin", "ARP_RUN_TOKEN=run-token", "AGENTD_FAKE_MODE=x", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1"} {
		if !slices.Contains(env, keep) {
			t.Errorf("missing %s in %s", keep, got)
		}
	}
	for _, drop := range []string{"device-secret", "AGENTD_X", "stale", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=0"} {
		if strings.Contains(got, drop) {
			t.Errorf("leaked %s in %s", drop, got)
		}
	}
}

// End to end: a parent ARP_DEVICE_TOKEN / AGENTD_X never reaches the CLI.
func TestDaemonEnvNeverReachesCLI(t *testing.T) {
	t.Setenv("ARP_DEVICE_TOKEN", "device-secret")
	t.Setenv("AGENTD_X", "1")
	envLog := filepath.Join(t.TempDir(), "env")
	s, _ := start(t, tPlain, "", 0, drivers.RunSpec{Env: map[string]string{"AGENTD_FAKE_ENV_LOG": envLog}}, nil)
	if _, r := drain(t, s); r.Status != drivers.StatusCompleted {
		t.Fatalf("result %+v", r)
	}
	b, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "device-secret") || strings.Contains(string(b), "AGENTD_X=") {
		t.Fatalf("daemon env leaked to the CLI:\n%s", b)
	}
	if !strings.Contains(string(b), "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1") {
		t.Fatal("background tasks not disabled")
	}
}

// Settings files are not loaded: their allow-rules and hooks would approve
// tools without asking the hook (verified with the real CLI, see
// TestSmokeSettingsAllowRulesDoNotBypassHook).
func TestNoSettingSourcesAreLoaded(t *testing.T) {
	args, err := buildArgs(drivers.RunSpec{})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(args, "--setting-sources")
	if i < 0 || i+1 >= len(args) || args[i+1] != "" {
		t.Fatalf("--setting-sources \"\" missing: %q", args)
	}
	if slices.Contains(args, "--settings") {
		t.Fatalf("--settings must not be passed: %q", args)
	}
}

// The idle timer does not run after the result frame: a CLI slower than the
// idle timeout to exit still completes (ExitGrace bounds the exit).
func TestIdleTimeoutDoesNotFireAfterResult(t *testing.T) {
	// IdleTimeout must stay shorter than ExitGrace, so the lingering CLI is
	// still alive when the idle timer would fire after the result; it must be
	// long enough not to fire before the result on a loaded machine.
	s, _ := start(t, tPlain, "linger", 0, drivers.RunSpec{Limits: drivers.Limits{IdleTimeout: 500 * time.Millisecond}},
		&Driver{StopGrace: 300 * time.Millisecond, ExitGrace: 1500 * time.Millisecond})
	_, r := drain(t, s)
	if r.Status != drivers.StatusCompleted || r.Output != "OK" {
		t.Fatalf("result %+v", r)
	}
}

// With no setting source the CLI skips the workdir CLAUDE.md (verified with
// the real CLI): the driver passes the brief file explicitly, only if it
// exists, and does not let ExtraArgs pass another one.
func TestBriefFileIsPassedExplicitly(t *testing.T) {
	dir := t.TempDir()
	args, err := buildArgs(drivers.RunSpec{Workdir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(args, "--append-system-prompt-file") {
		t.Fatalf("no brief, yet the flag is passed: %q", args)
	}
	brief := filepath.Join(dir, "CLAUDE.md")
	if err := os.WriteFile(brief, []byte("# brief\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args, err = buildArgs(drivers.RunSpec{Workdir: dir})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(args, "--append-system-prompt-file")
	if i < 0 || args[i+1] != brief {
		t.Fatalf("brief not passed: %q", args)
	}
	if _, err := buildArgs(drivers.RunSpec{ExtraArgs: []string{"--append-system-prompt-file=/x"}}); err == nil {
		t.Fatal("--append-system-prompt-file accepted in ExtraArgs")
	}
}
