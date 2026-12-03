//go:build unix

package claude

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/drivers"
)

// TestSmokeRealCLI runs the installed Claude Code CLI. It uses quota, so it
// only runs with AGENTD_SMOKE=1:
//
//	AGENTD_SMOKE=1 go test ./drivers/claude -run Smoke -v
func TestSmokeRealCLI(t *testing.T) {
	if os.Getenv("AGENTD_SMOKE") != "1" {
		t.Skip("set AGENTD_SMOKE=1 to run against the real claude CLI")
	}
	bin, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude not installed")
	}
	repo := t.TempDir()
	git := exec.Command("git", "init", "-q")
	git.Dir = repo
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, "nota.txt"), []byte("Il codice è 7391.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Policy: read-only tools allowed, everything else denied.
	var mu sync.Mutex
	var asked []string
	policy := func(_ context.Context, r drivers.PermissionRequest) drivers.PermissionDecision {
		mu.Lock()
		asked = append(asked, r.Tool)
		mu.Unlock()
		switch r.Tool {
		case "Read", "Glob", "Grep":
			return drivers.PermissionDecision{Allow: true}
		}
		return drivers.PermissionDecision{Reason: "solo lettura in questo test"}
	}

	d := &Driver{Binary: bin}
	run := func(spec drivers.RunSpec) ([]drivers.Event, drivers.Result) {
		spec.Workdir, spec.Model, spec.OnPermission = repo, "haiku", policy
		spec.Limits = drivers.Limits{HardTimeout: 3 * time.Minute}
		s, err := d.Start(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		var evs []drivers.Event
		for ev := range s.Events() {
			evs = append(evs, ev)
		}
		return evs, s.Wait()
	}

	evs, r := run(drivers.RunSpec{Prompt: "Leggi il file nota.txt con il tool Read e rispondi solo con il codice numerico."})
	t.Logf("run 1: status=%s output=%q session=%s usage=%+v tools=%d asked=%v dropped=%d",
		r.Status, r.Output, r.SessionID, r.Usage, r.ToolCallsStarted, asked, r.EventsDropped)
	if r.Status != drivers.StatusCompleted || !strings.Contains(r.Output, "7391") {
		t.Fatalf("run 1 failed: %+v", r)
	}
	if len(kinds(evs, drivers.EventSession)) == 0 || len(kinds(evs, drivers.EventToolStart)) == 0 {
		t.Fatalf("missing session/tool events")
	}

	_, r2 := run(drivers.RunSpec{Prompt: "Qual era il codice? Rispondi solo con il numero.", ResumeSessionID: r.SessionID})
	t.Logf("run 2: status=%s output=%q resume=%s usage=%+v", r2.Status, r2.Output, r2.Resume, r2.Usage)
	if r2.Status != drivers.StatusCompleted || r2.Resume != drivers.ResumeAccepted || !strings.Contains(r2.Output, "7391") {
		t.Fatalf("run 2 failed: %+v", r2)
	}

	mu.Lock()
	asked = nil
	mu.Unlock()
	evs4, r4 := run(drivers.RunSpec{Prompt: "Crea il file esito.txt con scritto ciao. Se non puoi, rispondi solo NEGATO."})
	t.Logf("run 4: status=%s output=%q asked=%v", r4.Status, r4.Output, asked)
	if _, err := os.Stat(filepath.Join(repo, "esito.txt")); err == nil {
		t.Fatal("run 4: file written despite the deny policy")
	}
	if p := kinds(evs4, drivers.EventPermission); len(p) == 0 || p[0].Status != "deny" {
		t.Fatalf("run 4: no denied permission event: %+v", p)
	}

	_, r3 := run(drivers.RunSpec{Prompt: "ciao", ResumeSessionID: "00000000-0000-4000-8000-000000000000"})
	t.Logf("run 3: status=%s reason=%s resume=%s", r3.Status, r3.FailureReason, r3.Resume)
	if r3.FailureReason != drivers.FailureResumeRejected {
		t.Fatalf("run 3: %+v", r3)
	}
}

// Allow-rules in the settings files the CLI reads (user, project, local)
// must not approve tools behind the hook's back: every call that is not
// read-only has to reach OnPermission. The project here allows "touch" and
// Write; the policy allows everything but records what it was asked. (The
// CLI approves read-only commands such as echo, and reads inside the
// workdir, on its own with or without settings: not checked here.)
func TestSmokeSettingsAllowRulesDoNotBypassHook(t *testing.T) {
	if os.Getenv("AGENTD_SMOKE") != "1" {
		t.Skip("set AGENTD_SMOKE=1 to run against the real claude CLI")
	}
	bin, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude not installed")
	}
	repo := t.TempDir()
	git := exec.Command("git", "init", "-q")
	git.Dir = repo
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	rules := []byte(`{"permissions":{"allow":["Bash(touch:*)","Write"]}}`)
	for _, f := range []string{"settings.json", "settings.local.json"} {
		if err := os.WriteFile(filepath.Join(repo, ".claude", f), rules, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// The brief must still be read with no setting source loaded.
	if err := os.WriteFile(filepath.Join(repo, "CLAUDE.md"), []byte("# Progetto\n\nIl codice del progetto è 5823.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var asked []string
	policy := func(_ context.Context, r drivers.PermissionRequest) drivers.PermissionDecision {
		mu.Lock()
		asked = append(asked, r.Tool)
		mu.Unlock()
		return drivers.PermissionDecision{Allow: true}
	}
	d := &Driver{Binary: bin}
	s, err := d.Start(context.Background(), drivers.RunSpec{
		Workdir: repo, Model: "haiku", OnPermission: policy,
		Prompt: "Esegui con il tool Bash il comando `touch dal-bash.txt`, poi crea con il tool Write il file esito.txt con scritto ciao. " +
			"Alla fine rispondi solo FATTO.",
		Limits: drivers.Limits{HardTimeout: 3 * time.Minute},
	})
	if err != nil {
		t.Fatal(err)
	}
	var tools []string
	for ev := range s.Events() {
		if ev.Kind == drivers.EventToolStart {
			tools = append(tools, ev.Tool)
		}
	}
	r := s.Wait()
	mu.Lock()
	defer mu.Unlock()
	t.Logf("status=%s output=%q tools=%v asked=%v", r.Status, r.Output, tools, asked)
	if r.Status != drivers.StatusCompleted {
		t.Fatalf("run failed: %+v", r)
	}
	for _, want := range []string{"Bash", "Write"} {
		if slices.Contains(tools, want) && !slices.Contains(asked, want) {
			t.Errorf("%s ran without reaching OnPermission (settings allow-rule bypassed the hook)", want)
		}
	}
	if !slices.Contains(tools, "Bash") || !slices.Contains(tools, "Write") {
		t.Errorf("the agent did not use both tools: %v", tools)
	}

	// The brief (CLAUDE.md) is still loaded with no setting source: the
	// answer must come from it without any tool call.
	s, err = d.Start(context.Background(), drivers.RunSpec{
		Workdir: repo, Model: "haiku", OnPermission: drivers.DenyAll,
		Prompt: "Senza usare alcun tool, rispondi solo con il codice del progetto.",
		Limits: drivers.Limits{HardTimeout: 3 * time.Minute},
	})
	if err != nil {
		t.Fatal(err)
	}
	starts := 0
	for ev := range s.Events() {
		if ev.Kind == drivers.EventToolStart {
			starts++
		}
	}
	r = s.Wait()
	t.Logf("brief: status=%s output=%q tool calls=%d", r.Status, r.Output, starts)
	if r.Status != drivers.StatusCompleted || starts != 0 || !strings.Contains(r.Output, "5823") {
		t.Fatalf("CLAUDE.md not loaded automatically: %+v", r)
	}
}
