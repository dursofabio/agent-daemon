package inject

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/dursofabio/agent-daemon/arp"
)

type flagCall struct {
	dir   string
	paths []string
	on    bool
}

type fakeFlagger struct {
	mu    sync.Mutex
	calls []flagCall
	fail  error
}

func (f *fakeFlagger) SetSkipWorktree(_ context.Context, dir string, paths []string, on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, flagCall{dir, slices.Clone(paths), on})
	return f.fail
}

func brief(s string) arp.Brief {
	sum := sha256.Sum256([]byte(s))
	return arp.Brief{Content: s, SHA256: hex.EncodeToString(sum[:])}
}

func setup(t *testing.T, fl IndexFlagger) (workdir, state string, in *Injector) {
	t.Helper()
	workdir, state = t.TempDir(), t.TempDir()
	in, err := Open(context.Background(), workdir, state, fl)
	if err != nil {
		t.Fatal(err)
	}
	return workdir, state, in
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInjectAndRestoreByteExact(t *testing.T) {
	const content = "Follow the house rules.\nAlways run the tests.\n"
	for _, tc := range []struct {
		name, orig, want string
	}{
		{"trailing newline", "# Project\n\nUser rules.\n",
			"# Project\n\nUser rules.\n\n" + BeginMarker + "\nFollow the house rules.\nAlways run the tests.\n" + EndMarker + "\n"},
		{"no trailing newline", "# Project\nUser rules.",
			"# Project\nUser rules.\n\n" + BeginMarker + "\nFollow the house rules.\nAlways run the tests.\n" + EndMarker + "\n"},
		{"crlf", "# Project\r\nUser rules.\r\n",
			"# Project\r\nUser rules.\r\n\r\n" + BeginMarker + "\r\nFollow the house rules.\r\nAlways run the tests.\r\n" + EndMarker + "\r\n"},
		{"crlf no trailing newline", "# Project\r\nUser rules.",
			"# Project\r\nUser rules.\r\n\r\n" + BeginMarker + "\r\nFollow the house rules.\r\nAlways run the tests.\r\n" + EndMarker + "\r\n"},
		{"replace existing block", "top\n" + BeginMarker + "\nold\n" + EndMarker + "\nbottom",
			"top\n" + BeginMarker + "\nFollow the house rules.\nAlways run the tests.\n" + EndMarker + "\nbottom"},
		{"empty file", "", BeginMarker + "\nFollow the house rules.\nAlways run the tests.\n" + EndMarker + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fl := &fakeFlagger{}
			wd, _, in := setup(t, fl)
			p := filepath.Join(wd, "CLAUDE.md")
			if err := os.WriteFile(p, []byte(tc.orig), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := in.InjectBrief(context.Background(), "CLAUDE.md", brief(content)); err != nil {
				t.Fatal(err)
			}
			if got := read(t, p); got != tc.want {
				t.Fatalf("injected:\n%q\nwant\n%q", got, tc.want)
			}
			// Injecting again (next turn) is stable: the block is replaced, not stacked.
			if err := in.InjectBrief(context.Background(), "CLAUDE.md", brief(content)); err != nil {
				t.Fatal(err)
			}
			if got := read(t, p); got != tc.want {
				t.Fatalf("second injection:\n%q", got)
			}
			if err := in.Withdraw(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := read(t, p); got != tc.orig {
				t.Fatalf("restored %q, want %q", got, tc.orig)
			}
			if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o640 {
				t.Fatalf("mode %v", fi.Mode())
			}
			// Lesson 17: skip-worktree, never info/exclude.
			want := []flagCall{{wd, []string{"CLAUDE.md"}, true}, {wd, []string{"CLAUDE.md"}, false}}
			if len(fl.calls) != 2 || fl.calls[0].on != true || fl.calls[1].on != false ||
				!slices.Equal(fl.calls[0].paths, want[0].paths) || fl.calls[0].dir != wd {
				t.Fatalf("flag calls %+v", fl.calls)
			}
		})
	}
}

func TestBriefIsByteIdenticalAcrossRuns(t *testing.T) {
	orig := []byte("user\n")
	a := RenderBrief(orig, "rules\n")
	b := RenderBrief(orig, "rules\n")
	if !bytes.Equal(a, b) {
		t.Fatal("render is not deterministic")
	}
	wd1, _, in1 := setup(t, nil)
	wd2, _, in2 := setup(t, nil)
	for _, x := range []struct {
		wd string
		in *Injector
	}{{wd1, in1}, {wd2, in2}} {
		_ = os.WriteFile(filepath.Join(x.wd, "AGENTS.md"), orig, 0o644)
		if err := x.in.InjectBrief(context.Background(), "AGENTS.md", brief("rules\n")); err != nil {
			t.Fatal(err)
		}
	}
	if read(t, filepath.Join(wd1, "AGENTS.md")) != read(t, filepath.Join(wd2, "AGENTS.md")) {
		t.Fatal("two runs produced different briefs")
	}
}

func TestCreatedFileIsWithdrawn(t *testing.T) {
	fl := &fakeFlagger{}
	wd, _, in := setup(t, fl)
	if err := in.InjectBrief(context.Background(), "CLAUDE.md", brief("rules")); err != nil {
		t.Fatal(err)
	}
	if err := in.WriteFiles(context.Background(), []File{{Rel: ".claude/skills/review/SKILL.md", Data: []byte("x")}}); err != nil {
		t.Fatal(err)
	}
	paths := in.Paths()
	for _, want := range []string{"CLAUDE.md", ".claude/skills/review/SKILL.md", ".claude", ".claude/skills", ".claude/skills/review"} {
		if !slices.Contains(paths, want) {
			t.Errorf("Paths() = %v, missing %s", paths, want)
		}
	}
	// New files are not in the index: no skip-worktree for them.
	if len(fl.calls) != 0 {
		t.Fatalf("skip-worktree on untracked files: %+v", fl.calls)
	}
	if err := in.Withdraw(context.Background()); err != nil {
		t.Fatal(err)
	}
	if des, _ := os.ReadDir(wd); len(des) != 0 {
		t.Fatalf("workdir not clean: %v", des)
	}
}

func TestWithdrawKeepsAgentFilesInCreatedDirs(t *testing.T) {
	wd, _, in := setup(t, nil)
	_ = in.WriteFiles(context.Background(), []File{{Rel: ".claude/skills/a/SKILL.md", Data: []byte("x")}})
	_ = os.WriteFile(filepath.Join(wd, ".claude", "agent-notes.md"), []byte("mine"), 0o644)
	if err := in.Withdraw(context.Background()); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(wd, ".claude", "agent-notes.md")) != "mine" {
		t.Fatal("agent file lost")
	}
	if _, err := os.Stat(filepath.Join(wd, ".claude", "skills")); !os.IsNotExist(err) {
		t.Fatal("injected dir left behind")
	}
}

func TestAgentEditIsKeptAsConflict(t *testing.T) {
	wd, state, in := setup(t, nil)
	p := filepath.Join(wd, "CLAUDE.md")
	_ = os.WriteFile(p, []byte("orig"), 0o644)
	_ = in.InjectBrief(context.Background(), "CLAUDE.md", brief("rules"))
	_ = os.WriteFile(p, []byte("agent rewrote it"), 0o644)
	if err := in.Withdraw(context.Background()); err != nil {
		t.Fatal(err)
	}
	if read(t, p) != "orig" {
		t.Fatal("original not restored")
	}
	if got := read(t, filepath.Join(state, "inject", "conflicts", "CLAUDE.md")); got != "agent rewrote it" {
		t.Fatalf("conflict copy %q", got)
	}
}

func TestCrashRecoveryFromManifest(t *testing.T) {
	const orig = "user line without newline"
	fl := &fakeFlagger{}
	wd, state, in := setup(t, fl)
	p := filepath.Join(wd, "AGENTS.md")
	_ = os.WriteFile(p, []byte(orig), 0o600)
	if err := in.InjectBrief(context.Background(), "AGENTS.md", brief("rules")); err != nil {
		t.Fatal(err)
	}
	if err := in.WriteFiles(context.Background(), []File{{Rel: "skills/x/SKILL.md", Data: []byte("s")}}); err != nil {
		t.Fatal(err)
	}
	// The daemon dies here. On the next start Open recovers.
	fl2 := &fakeFlagger{}
	in2, err := Open(context.Background(), wd, state, fl2)
	if err != nil {
		t.Fatal(err)
	}
	if read(t, p) != orig {
		t.Fatalf("not recovered: %q", read(t, p))
	}
	if _, err := os.Stat(filepath.Join(wd, "skills")); !os.IsNotExist(err) {
		t.Fatal("created dir survived recovery")
	}
	if len(fl2.calls) != 1 || fl2.calls[0].on || !slices.Equal(fl2.calls[0].paths, []string{"AGENTS.md"}) {
		t.Fatalf("recovery flag calls %+v", fl2.calls)
	}
	if _, err := os.Stat(filepath.Join(state, "inject", manifestName)); !os.IsNotExist(err) {
		t.Fatal("manifest survived recovery")
	}
	if err := in2.Withdraw(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A crash after the manifest was written but before the target was: recovery
// must leave the untouched original as is (and not call it a conflict).
func TestCrashBeforeTargetWrite(t *testing.T) {
	fl := &fakeFlagger{fail: errors.New("git died")}
	wd, state, in := setup(t, fl)
	p := filepath.Join(wd, "CLAUDE.md")
	_ = os.WriteFile(p, []byte("orig\r\n"), 0o644)
	// SetSkipWorktree fails after the manifest is saved: the target is untouched.
	if err := in.InjectBrief(context.Background(), "CLAUDE.md", brief("rules")); err == nil {
		t.Fatal("expected error")
	}
	if read(t, p) != "orig\r\n" {
		t.Fatal("target written despite failure")
	}
	if err := Recover(context.Background(), state, &fakeFlagger{}); err != nil {
		t.Fatal(err)
	}
	if read(t, p) != "orig\r\n" {
		t.Fatal("recovery changed the original")
	}
	if _, err := os.Stat(filepath.Join(state, "inject", "conflicts")); !os.IsNotExist(err) {
		t.Fatal("untouched original treated as conflict")
	}
	if err := Recover(context.Background(), state, nil); err != nil { // idempotent
		t.Fatal(err)
	}
}

func TestRefusesUnsafeTargets(t *testing.T) {
	wd, _, in := setup(t, nil)
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(outside, "AGENTS.md"), []byte("elsewhere"), 0o644)
	_ = os.Symlink(filepath.Join(outside, "AGENTS.md"), filepath.Join(wd, "CLAUDE.md"))
	_ = os.Symlink(outside, filepath.Join(wd, "linked"))
	if err := in.InjectBrief(context.Background(), "CLAUDE.md", brief("x")); err == nil {
		t.Error("symlinked brief file accepted")
	}
	for _, rel := range []string{"../x", "/etc/x", "linked/AGENTS.md"} {
		if err := in.WriteFiles(context.Background(), []File{{Rel: rel, Data: []byte("x")}}); err == nil {
			t.Errorf("%s accepted", rel)
		}
	}
	if read(t, filepath.Join(outside, "AGENTS.md")) != "elsewhere" {
		t.Fatal("wrote outside the workdir")
	}
	if err := in.InjectBrief(context.Background(), "CLAUDE.md", arp.Brief{Content: "x", SHA256: strings.Repeat("0", 64)}); err == nil {
		t.Error("brief digest mismatch accepted")
	}
}
