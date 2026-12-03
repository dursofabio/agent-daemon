//go:build unix

package claude

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dursofabio/agent-daemon/drivers"
	"github.com/dursofabio/agent-daemon/drivers/discovery"
)

// Synthetic error results. The field names (is_error, subtype, errors,
// result, api_error_status: null on success) are those of the 2.1.332
// transcripts in testdata; the values of a failing turn (a numeric status,
// the "API Error: ..." texts, the api_error kinds) are assumptions. Tight,
// anchored patterns, as in lesson 8: a false positive retries a run.
func TestProviderNetworkErrorPatterns(t *testing.T) {
	cases := []struct {
		name  string
		frame string
		want  bool
	}{
		{"529 status", `{"is_error":true,"api_error_status":529}`, true},
		{"503 status", `{"is_error":true,"api_error_status":503}`, true},
		{"429 status", `{"is_error":true,"api_error_status":429}`, true},
		{"numeric string status", `{"is_error":true,"api_error_status":"502"}`, true},
		{"400 status wins over text", `{"is_error":true,"api_error_status":400,"result":"API Error: 500 boom"}`, false},
		{"401 status", `{"is_error":true,"api_error_status":401}`, false},
		{"null status, 529 text", `{"is_error":true,"api_error_status":null,"result":"API Error: 529 {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}"}`, true},
		{"500 text in errors", `{"is_error":true,"subtype":"error_during_execution","errors":["API Error: 500 {\"type\":\"error\",\"error\":{\"type\":\"api_error\"}}"]}`, true},
		{"repeated overload", `{"is_error":true,"result":"API Error: Repeated 529 Overloaded errors"}`, true},
		{"connection error", `{"is_error":true,"result":"API Error: Connection error."}`, true},
		{"timeout", `{"is_error":true,"result":"API Error: Request timed out."}`, true},
		{"errno", `{"is_error":true,"result":"API Error: fetch failed (ECONNRESET)"}`, true},
		{"overloaded kind", `{"is_error":true,"api_error":"overloaded_error"}`, true},
		// not network
		{"400 text", `{"is_error":true,"result":"API Error: 400 {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\"}}"}`, false},
		{"429 text only (may be a usage limit)", `{"is_error":true,"result":"API Error: 429 rate limited"}`, false},
		{"usage limit text", `{"is_error":true,"result":"Usage limit reached, resets at 5pm"}`, false},
		{"not anchored", `{"is_error":true,"result":"I saw API Error: 529 earlier"}`, false},
		{"history kind", `{"is_error":true,"api_error":"tool_history_mismatch"}`, false},
		{"resume missing (real 2.1.332 shape)", `{"is_error":true,"subtype":"error_during_execution","errors":["No conversation found with session ID: x"]}`, false},
	}
	for _, tc := range cases {
		var f frame
		if err := json.Unmarshal([]byte(tc.frame), &f); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := providerNetworkError(&f); got != tc.want {
			t.Errorf("%s: providerNetworkError = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A type surprise in api_error_status must not fail the whole result frame.
func TestAPIErrorStatusOddTypeKeepsFrame(t *testing.T) {
	var f frame
	if err := json.Unmarshal([]byte(`{"type":"result","is_error":true,"api_error_status":{"code":529}}`), &f); err != nil {
		t.Fatal(err)
	}
	if f.Type != "result" || providerNetworkError(&f) {
		t.Fatalf("frame %+v", f)
	}
}

func overloaded(m map[string]any) {
	m["is_error"] = true
	m["subtype"] = "success"
	m["api_error_status"] = 529
	m["result"] = `API Error: 529 {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
}

func TestProviderNetworkFailureIsRetryable(t *testing.T) {
	s, _ := start(t, synth(t, tPlain, overloaded), "", 1, drivers.RunSpec{}, nil)
	_, r := drain(t, s)
	if r.Status != drivers.StatusFailed || r.FailureReason != drivers.FailureProviderNetwork ||
		!r.ProviderNetworkError || r.SessionPoisoned || r.Output != "" || r.ToolCallsStarted != 0 {
		t.Fatalf("result %+v", r)
	}
}

// Lesson 14: after a tool ran, a network error is not retried from scratch.
func TestProviderNetworkAfterToolCallIsNotRetryable(t *testing.T) {
	var mu sync.Mutex
	var seen []drivers.PermissionRequest
	s, _ := start(t, synth(t, tTools, overloaded), "", 1, drivers.RunSpec{OnPermission: allowAll(&mu, &seen)}, nil)
	_, r := drain(t, s)
	if r.ToolCallsStarted == 0 {
		t.Fatal("transcript has no tool call: the test proves nothing")
	}
	if r.FailureReason != drivers.FailureAgentError || !r.ProviderNetworkError || r.SessionPoisoned {
		t.Fatalf("result %+v", r)
	}
}

// Lesson 14: a tool_use that only started streaming (the connection dropped
// before its assistant frame) counts as started.
func TestProviderNetworkAfterStreamedToolStartIsNotRetryable(t *testing.T) {
	p := synthLines(t, tPlain, func(frames []map[string]any) []map[string]any {
		for _, f := range frames {
			if f["type"] == "result" {
				overloaded(f)
			}
		}
		return insertBefore(frames, "result", map[string]any{
			"type": "stream_event", "session_id": plainSessionID, "parent_tool_use_id": nil,
			"event": map[string]any{"type": "content_block_start", "index": 1,
				"content_block": map[string]any{"type": "tool_use", "id": "toolu_x", "name": "Bash", "input": map[string]any{}}},
		})
	})
	s, _ := start(t, p, "", 1, drivers.RunSpec{}, nil)
	_, r := drain(t, s)
	if r.FailureReason != drivers.FailureAgentError || !r.ProviderNetworkError || r.ToolCallsStarted != 0 {
		t.Fatalf("result %+v", r)
	}
}

// A successful answer that talks about API errors is a success.
func TestNetworkTextInSuccessfulAnswer(t *testing.T) {
	p := synth(t, tPlain, func(m map[string]any) { m["result"] = "API Error: 529 is what you get when overloaded" })
	s, _ := start(t, p, "", 0, drivers.RunSpec{}, nil)
	_, r := drain(t, s)
	if r.Status != drivers.StatusCompleted || r.ProviderNetworkError {
		t.Fatalf("result %+v", r)
	}
}

// Without Binary the driver resolves the CLI through discovery: here an
// override variable (never the real login shell in tests).
func TestBinaryFromOverrideVariable(t *testing.T) {
	d := &Driver{Resolver: &discovery.Resolver{
		Environ: func() []string { return []string{"AGENTD_CLAUDE_PATH=" + os.Args[0]} },
		Shell:   "/bin/false",
	}}
	s, _ := start(t, tPlain, "", 0, drivers.RunSpec{}, d)
	if _, r := drain(t, s); r.Status != drivers.StatusCompleted {
		t.Fatalf("result %+v", r)
	}
}

// Lesson 4: a CLI found through the login shell runs with the login PATH,
// unless RunSpec.Env sets PATH on purpose.
func TestLoginShellPATHIsExported(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(os.Args[0], filepath.Join(bin, "claude")); err != nil {
		t.Fatal(err)
	}
	loginPATH := bin + ":/usr/bin:/bin"
	shell := filepath.Join(dir, "fakeshell")
	if err := os.WriteFile(shell, []byte("#!/bin/sh\nPATH='"+loginPATH+"'; export PATH\nexec /bin/sh -c \"$2\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	newDriver := func() *Driver {
		return &Driver{Resolver: &discovery.Resolver{
			Environ: func() []string { return []string{"PATH=/usr/bin:/bin", "HOME=" + dir} },
			Shell:   shell,
		}}
	}
	for _, tc := range []struct {
		name, setPATH, want string
	}{
		{"login PATH", "", "PATH=" + loginPATH},
		{"explicit PATH wins", "/explicit", "PATH=/explicit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envLog := filepath.Join(t.TempDir(), "env")
			env := map[string]string{"AGENTD_FAKE_ENV_LOG": envLog}
			if tc.setPATH != "" {
				env["PATH"] = tc.setPATH
			}
			s, _ := start(t, tPlain, "", 0, drivers.RunSpec{Env: env}, newDriver())
			if _, r := drain(t, s); r.Status != drivers.StatusCompleted {
				t.Fatalf("result %+v", r)
			}
			b, err := os.ReadFile(envLog)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains("\n"+string(b)+"\n", "\n"+tc.want+"\n") {
				t.Fatalf("want %s in the CLI env", tc.want)
			}
		})
	}
}
