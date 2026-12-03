//go:build unix

package gitx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// isolate keeps git away from the developer's config and from the
// agent-daemon checkout the tests run in.
func isolate(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", root)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	return root
}

func mustRun(t *testing.T, g *Git, dir string, args ...string) string {
	t.Helper()
	out, err := g.Run(context.Background(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func newRepo(t *testing.T, g *Git) string {
	t.Helper()
	dir := filepath.Join(isolate(t), "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustRun(t, g, dir, "init", "-q", "-b", "main")
	return dir
}

func TestErrorCarriesExitCodeAndStderr(t *testing.T) {
	g := New(Options{})
	dir := newRepo(t, g)
	_, err := g.Run(context.Background(), dir, "rev-parse", "--verify", "refs/heads/nope")
	var ge *Error
	if !errors.As(err, &ge) {
		t.Fatalf("want *Error, got %v", err)
	}
	if ge.ExitCode != 128 || !strings.Contains(ge.Stderr, "fatal") {
		t.Fatalf("exit=%d stderr=%q", ge.ExitCode, ge.Stderr)
	}
	if ExitCode(err) != 128 {
		t.Fatal("ExitCode helper")
	}
}

func TestNonInteractiveEnvironment(t *testing.T) {
	isolate(t)
	t.Setenv("GIT_DIR", "/nonexistent") // must be stripped
	dir := t.TempDir()
	script := filepath.Join(dir, "git")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec env\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	g := New(Options{Binary: script})
	out, err := g.Exec(context.Background(), Cmd{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	env := string(out)
	for _, want := range []string{"GIT_TERMINAL_PROMPT=0\n", "GCM_INTERACTIVE=never\n", "GIT_ASKPASS=\n", "SSH_ASKPASS=\n", "LC_ALL=C\n", "GIT_OPTIONAL_LOCKS=0\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(env, "GIT_DIR=") {
		t.Error("GIT_DIR leaked")
	}
}

// Lesson 3 and lesson 2: a hung git (and its grandchild) is killed as a group
// when the per-call timeout expires; pipes held by the grandchild do not block.
func TestTimeoutKillsProcessGroup(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := filepath.Join(dir, "git")
	body := "#!/bin/sh\nsleep 30 &\necho $! > " + pidFile + "\nwait\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	g := New(Options{Binary: script, Timeout: 1500 * time.Millisecond})
	start := time.Now()
	_, err := g.Run(context.Background(), dir, "status")
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("want ErrTimeout, got %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d still alive", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The caller's own deadline is reported as such, not as our timeout.
func TestCallerDeadlineIsNotErrTimeout(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "git")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	g := New(Options{Binary: script})
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_, err := g.Run(ctx, dir, "status")
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v", err)
	}
}

func TestContextCancelStopsGit(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "git")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	g := New(Options{Binary: script})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err := g.Run(ctx, dir, "status")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

// Lesson 17: the brief injector hides its edits with skip-worktree because a
// linked worktree's info/exclude is the user's shared file.
func TestSetSkipWorktreeLesson17(t *testing.T) {
	g := New(Options{})
	dir := newRepo(t, g)
	for _, f := range []string{"CLAUDE.md", "sub/AGENTS.md", "other.txt"} {
		p := filepath.Join(dir, f)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustRun(t, g, dir, "add", "-A")
	mustRun(t, g, dir, "commit", "-q", "-m", "init")

	ctx := context.Background()
	sub := filepath.Join(dir, "sub")
	// Relative to a subdirectory; an untracked path and a glob-looking path
	// are no-ops.
	if err := g.SetSkipWorktree(ctx, sub, []string{"AGENTS.md", "untracked.md", "*"}, true); err != nil {
		t.Fatal(err)
	}
	if err := g.SetSkipWorktree(ctx, dir, []string{"CLAUDE.md"}, true); err != nil {
		t.Fatal(err)
	}
	flags := mustRun(t, g, dir, "ls-files", "-v")
	for _, want := range []string{"S CLAUDE.md", "S sub/AGENTS.md", "H other.txt"} {
		if !strings.Contains(flags, want) {
			t.Fatalf("ls-files -v:\n%s\nmissing %q", flags, want)
		}
	}
	// Modifications to skip-worktree files are invisible to status.
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("brief\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if st := mustRun(t, g, dir, "status", "--porcelain"); st != "" {
		t.Fatalf("status: %q", st)
	}
	if err := g.SetSkipWorktree(ctx, dir, []string{"CLAUDE.md", "sub/AGENTS.md"}, false); err != nil {
		t.Fatal(err)
	}
	if flags := mustRun(t, g, dir, "ls-files", "-v"); strings.Contains(flags, "S ") {
		t.Fatalf("still skip-worktree:\n%s", flags)
	}
	if err := g.SetSkipWorktree(ctx, dir, []string{"nope.md"}, true); err != nil {
		t.Fatalf("untracked only: %v", err)
	}
}

func TestSplitZ(t *testing.T) {
	if got := SplitZ([]byte("a\x00b c\x00\n")); len(got) != 2 || got[1] != "b c" {
		t.Fatalf("%q", got)
	}
	if got := SplitZ([]byte("\n")); got != nil {
		t.Fatalf("%q", got)
	}
}
