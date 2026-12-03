package inject

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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

// The agent's own edits to a brief file are its work: only our block (and
// the separator we added) comes out.
func TestAgentEditsToBriefAreKept(t *testing.T) {
	const rules = "rules\n"
	for _, tc := range []struct {
		name, orig string
		edit       func(written string) string
		want       string
	}{
		{"edit above the block", "# P\n\nuser rules\n",
			func(w string) string { return strings.Replace(w, "user rules", "user rules, improved", 1) },
			"# P\n\nuser rules, improved\n"},
		{"append after the block", "# P\nuser\n",
			func(w string) string { return w + "agent note\n" },
			"# P\nuser\nagent note\n"},
		{"append after the block, no final newline", "# P\nuser",
			func(w string) string { return w + "agent note\n" },
			"# P\nuser\nagent note\n"},
		{"edit last line, no final newline", "# P\nuser",
			func(w string) string { return strings.Replace(w, "user", "user!", 1) },
			"# P\nuser!"},
		{"crlf", "a\r\nb\r\n",
			func(w string) string { return "x\r\n" + w },
			"x\r\na\r\nb\r\n"},
		{"replaced block comes back", "top\n" + BeginMarker + "\nold\n" + EndMarker + "\nbottom",
			func(w string) string { return w + "\nmore" },
			"top\n" + BeginMarker + "\nold\n" + EndMarker + "\nbottom\nmore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wd, state, in := setup(t, &fakeFlagger{})
			p := filepath.Join(wd, "CLAUDE.md")
			if err := os.WriteFile(p, []byte(tc.orig), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := in.InjectBrief(context.Background(), "CLAUDE.md", brief(rules)); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(tc.edit(read(t, p))), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := in.Withdraw(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := read(t, p); got != tc.want {
				t.Fatalf("withdrawn:\n%q\nwant\n%q", got, tc.want)
			}
			if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o640 {
				t.Fatalf("mode %v, want the original 0640", fi.Mode())
			}
			if c, err := Conflicts(state); err != nil || len(c) != 0 {
				t.Fatalf("conflicts %v %v", c, err)
			}
		})
	}
}

// When our block was edited or removed it cannot be taken out exactly: the
// original wins and the agent's version is saved as a conflict.
func TestAlteredBlockFallsBackToConflict(t *testing.T) {
	const orig = "orig\n"
	for _, tc := range []struct {
		name string
		edit func(written string) string
	}{
		{"edited inside the block", func(w string) string { return strings.Replace(w, "rules", "my rules", 1) }},
		{"block removed", func(string) string { return "agent rewrote it" }},
		{"block duplicated", func(w string) string { return w + w }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wd, state, in := setup(t, nil)
			p := filepath.Join(wd, "CLAUDE.md")
			_ = os.WriteFile(p, []byte(orig), 0o644)
			if err := in.InjectBrief(context.Background(), "CLAUDE.md", brief("rules")); err != nil {
				t.Fatal(err)
			}
			agent := tc.edit(read(t, p))
			_ = os.WriteFile(p, []byte(agent), 0o644)
			if err := in.Withdraw(context.Background()); err != nil {
				t.Fatal(err)
			}
			if read(t, p) != orig {
				t.Fatal("original not restored")
			}
			c, err := Conflicts(state)
			if err != nil || len(c) != 1 || c[0].Path != p || string(c[0].Data) != agent {
				t.Fatalf("conflicts %+v %v", c, err)
			}
			if err := ClearConflicts(state); err != nil {
				t.Fatal(err)
			}
			if c, _ := Conflicts(state); len(c) != 0 {
				t.Fatal("conflicts not cleared")
			}
		})
	}
}

func TestCreatedBriefKeepsOnlyAgentContent(t *testing.T) {
	for _, tc := range []struct {
		name, add string
		want      string // "" = file removed
	}{
		{"untouched", "", ""},
		{"whitespace only", "\n\n", ""},
		{"agent notes", "\n## Notes\nmine\n", "## Notes\nmine\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wd, state, in := setup(t, nil)
			p := filepath.Join(wd, "AGENTS.md")
			if err := in.InjectBrief(context.Background(), "AGENTS.md", brief("rules")); err != nil {
				t.Fatal(err)
			}
			if tc.add != "" {
				_ = os.WriteFile(p, []byte(read(t, p)+tc.add), 0o644)
			}
			if err := in.Withdraw(context.Background()); err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if _, err := os.Lstat(p); !os.IsNotExist(err) {
					t.Fatalf("file left: %q", read(t, p))
				}
			} else if got := read(t, p); got != tc.want {
				t.Fatalf("kept %q, want %q", got, tc.want)
			}
			if c, _ := Conflicts(state); len(c) != 0 {
				t.Fatalf("conflicts %+v", c)
			}
		})
	}
}

// Files that are not briefs (skills) have no block to strip: an edit is a
// conflict, and the file goes.
func TestEditedSkillIsConflict(t *testing.T) {
	wd, state, in := setup(t, nil)
	if err := in.WriteFiles(context.Background(), []File{{Rel: "skills/a/SKILL.md", Data: []byte("x")}}); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(wd, "skills", "a", "SKILL.md")
	_ = os.WriteFile(p, []byte("x, edited"), 0o644)
	if err := in.Withdraw(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatal("injected skill left")
	}
	if c, _ := Conflicts(state); len(c) != 1 || string(c[0].Data) != "x, edited" {
		t.Fatalf("conflicts %+v", c)
	}
}

func TestUnrender(t *testing.T) {
	orig := []byte("a\r\nb")
	w := RenderBrief(orig, "rules")
	// Located by markers: even an edited block comes out.
	edited := strings.Replace(string(w), "rules", "changed", 1) + "tail\r\n"
	got, ok := Unrender([]byte(edited), orig)
	if !ok || string(got) != "a\r\nb\r\ntail\r\n" {
		t.Fatalf("Unrender = %q, %v", got, ok)
	}
	if got, ok := Unrender(w, orig); !ok || !bytes.Equal(got, orig) {
		t.Fatalf("Unrender(rendered) = %q, %v", got, ok)
	}
	if _, ok := Unrender([]byte("x\n"+BeginMarker+"\nno end\n"), nil); ok {
		t.Fatal("block without end marker accepted")
	}
	if got, ok := Unrender(RenderBrief(nil, "r"), nil); !ok || len(got) != 0 {
		t.Fatalf("created file: %q %v", got, ok)
	}
}

func TestSymlinkedBriefIsFollowed(t *testing.T) {
	const orig = "# Shared rules\r\nno newline"
	for _, link := range []string{"AGENTS.md", "./docs/../AGENTS.md"} {
		t.Run(link, func(t *testing.T) {
			fl := &fakeFlagger{}
			wd, state, in := setup(t, fl)
			target := filepath.Join(wd, "AGENTS.md")
			lp := filepath.Join(wd, "CLAUDE.md")
			_ = os.MkdirAll(filepath.Join(wd, "docs"), 0o755)
			_ = os.WriteFile(target, []byte(orig), 0o600)
			if err := os.Symlink(link, lp); err != nil {
				t.Fatal(err)
			}
			if err := in.InjectBrief(context.Background(), "CLAUDE.md", brief("rules")); err != nil {
				t.Fatal(err)
			}
			if got := read(t, lp); !strings.HasPrefix(got, orig) || !strings.Contains(got, BeginMarker) {
				t.Fatalf("brief not visible through the link: %q", got)
			}
			if fi, _ := os.Lstat(lp); fi.Mode()&os.ModeSymlink == 0 {
				t.Fatal("link replaced by a regular file")
			}
			if p := in.Paths(); !slices.Equal(p, []string{"AGENTS.md"}) {
				t.Fatalf("Paths() = %v, want the target", p)
			}
			if b := in.Briefs(); !slices.Equal(b, []string{"AGENTS.md"}) {
				t.Fatalf("Briefs() = %v", b)
			}
			if len(fl.calls) != 1 || !slices.Equal(fl.calls[0].paths, []string{"AGENTS.md", "CLAUDE.md"}) {
				t.Fatalf("skip-worktree calls %+v", fl.calls)
			}
			// Next turn: the block is replaced in the target, not stacked.
			if err := in.InjectBrief(context.Background(), "CLAUDE.md", brief("rules")); err != nil {
				t.Fatal(err)
			}
			if strings.Count(read(t, target), BeginMarker) != 1 {
				t.Fatal("block stacked")
			}
			// Crash: recovery restores the target byte for byte.
			if err := Recover(context.Background(), state, fl); err != nil {
				t.Fatal(err)
			}
			if read(t, target) != orig {
				t.Fatalf("target not restored: %q", read(t, target))
			}
			if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o600 {
				t.Fatalf("mode %v", fi.Mode())
			}
			if got, _ := os.Readlink(lp); got != link {
				t.Fatalf("link changed: %q", got)
			}
			last := fl.calls[len(fl.calls)-1]
			if last.on || !slices.Equal(last.paths, []string{"AGENTS.md", "CLAUDE.md"}) {
				t.Fatalf("skip-worktree not cleared on both: %+v", last)
			}
		})
	}
}

// With a root (the worktree) above the workdir (a subpath), a brief file may
// link to a file of the root.
func TestSymlinkInsideRootFromSubpath(t *testing.T) {
	root := t.TempDir()
	wd := filepath.Join(root, "sub")
	_ = os.MkdirAll(wd, 0o755)
	_ = os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("root rules\n"), 0o644)
	_ = os.Symlink("../AGENTS.md", filepath.Join(wd, "CLAUDE.md"))
	fl := &fakeFlagger{}
	state := t.TempDir()
	in, err := Open(context.Background(), wd, state, fl, WithRoot(root))
	if err != nil {
		t.Fatal(err)
	}
	if err := in.InjectBrief(context.Background(), "CLAUDE.md", brief("rules")); err != nil {
		t.Fatal(err)
	}
	if err := in.WriteFiles(context.Background(), []File{{Rel: "skills/x/SKILL.md", Data: []byte("s")}}); err != nil {
		t.Fatal(err)
	}
	want := []string{"AGENTS.md", "sub/skills/x/SKILL.md", "sub/skills", "sub/skills/x"}
	if p := in.Paths(); !slices.Equal(p, want) {
		t.Fatalf("Paths() = %v, want %v", p, want)
	}
	if fl.calls[0].dir != root || !slices.Equal(fl.calls[0].paths, []string{"AGENTS.md", "sub/CLAUDE.md"}) {
		t.Fatalf("skip-worktree calls %+v", fl.calls)
	}
	if err := in.Withdraw(context.Background()); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(root, "AGENTS.md")) != "root rules\n" {
		t.Fatal("target not restored")
	}
	if _, err := os.Stat(filepath.Join(wd, "skills")); !os.IsNotExist(err) {
		t.Fatal("created dir left")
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
	_ = os.Symlink(outside, filepath.Join(wd, "linked"))
	_ = os.MkdirAll(filepath.Join(wd, "adir"), 0o755)
	_ = os.MkdirAll(filepath.Join(wd, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(wd, ".git", "config"), []byte("cfg"), 0o644)
	for _, tc := range []struct{ name, target, msg string }{
		{"outside", filepath.Join(outside, "AGENTS.md"), "outside the worktree"},
		{"outside via relative link", "linked/AGENTS.md", "outside the worktree"},
		{"dangling", "missing.md", "dangling"},
		{"directory", "adir", "not a regular file"},
		{"into .git", ".git/config", ".git"},
		{"loop", "CLAUDE.md", "CLAUDE.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(wd, "CLAUDE.md")
			_ = os.Remove(p)
			if err := os.Symlink(tc.target, p); err != nil {
				t.Fatal(err)
			}
			err := in.InjectBrief(context.Background(), "CLAUDE.md", brief("x"))
			if err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.msg)
			}
			if got, _ := os.Readlink(p); got != tc.target {
				t.Fatal("link touched")
			}
		})
	}
	for _, rel := range []string{"../x", "/etc/x", "linked/AGENTS.md"} {
		if err := in.WriteFiles(context.Background(), []File{{Rel: rel, Data: []byte("x")}}); err == nil {
			t.Errorf("%s accepted", rel)
		}
	}
	if read(t, filepath.Join(outside, "AGENTS.md")) != "elsewhere" || read(t, filepath.Join(wd, ".git", "config")) != "cfg" {
		t.Fatal("wrote through a refused link")
	}
	if err := in.InjectBrief(context.Background(), "CLAUDE.md", arp.Brief{Content: "x", SHA256: strings.Repeat("0", 64)}); err == nil {
		t.Error("brief digest mismatch accepted")
	}
}

// A Withdraw that fails after taking a file back (here: clearing
// skip-worktree) is retried without stripping again: the agent's kept edits
// must not turn into conflicts on the second pass.
func TestWithdrawRetryKeepsAgentEdits(t *testing.T) {
	for _, tracked := range []bool{true, false} {
		t.Run(fmt.Sprintf("tracked=%v", tracked), func(t *testing.T) {
			fl := &failOff{}
			wd, state, in := setup(t, fl)
			p := filepath.Join(wd, "CLAUDE.md")
			if tracked {
				_ = os.WriteFile(p, []byte("user\n"), 0o644)
			}
			if err := in.InjectBrief(context.Background(), "CLAUDE.md", brief("rules")); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(p, []byte("agent notes\n"+read(t, p)), 0o644)
			want := "agent notes\n"
			if tracked {
				want = "agent notes\nuser\n"
			}
			fl.fail = true
			if err := in.Withdraw(context.Background()); err == nil && tracked {
				t.Fatal("expected the skip-worktree failure")
			}
			fl.fail = false
			if err := Recover(context.Background(), state, fl); err != nil {
				t.Fatal(err)
			}
			if got := read(t, p); got != want {
				t.Fatalf("after retry %q, want %q", got, want)
			}
			if c, _ := Conflicts(state); len(c) != 0 {
				t.Fatalf("retry produced conflicts: %+v", c)
			}
		})
	}
}

type failOff struct{ fail bool }

func (f *failOff) SetSkipWorktree(_ context.Context, _ string, _ []string, on bool) error {
	if f.fail && !on {
		return errors.New("index.lock exists")
	}
	return nil
}
