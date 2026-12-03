//go:build unix

package worktree

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/workspace/gitx"
)

var bg = context.Background()

// testEnv isolates git from the developer's configuration. It goes through
// gitx.Options.Env (not t.Setenv) so that tests can run in parallel.
var testEnv = []string{
	"GIT_CEILING_DIRECTORIES=" + canon(os.TempDir()),
	"GIT_CONFIG_GLOBAL=/dev/null",
	"GIT_CONFIG_NOSYSTEM=1",
	"GIT_AUTHOR_NAME=Dev",
	"GIT_AUTHOR_EMAIL=dev@example.invalid",
	"GIT_COMMITTER_NAME=Dev",
	"GIT_COMMITTER_EMAIL=dev@example.invalid",
}

var testGit = gitx.New(gitx.Options{Env: testEnv})

func newManager(c Config) *Manager {
	c.Git = testGit
	return New(c)
}

// env returns a canonical temp root.
func env(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := testGit.Run(bg, dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fixture is a developer checkout with one commit plus a place for worktrees.
type fixture struct {
	root, repo, wts string
	m               *Manager
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := env(t)
	f := &fixture{root: root, repo: filepath.Join(root, "repo"), wts: filepath.Join(root, "wt"), m: newManager(Config{})}
	for _, d := range []string{f.repo, f.wts} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git(t, f.repo, "init", "-q", "-b", "main")
	write(t, filepath.Join(f.repo, "a.txt"), "a1\n")
	write(t, filepath.Join(f.repo, "b.txt"), "b1\n")
	write(t, filepath.Join(f.repo, "sub/s.txt"), "s1\n")
	write(t, filepath.Join(f.repo, ".gitignore"), "*.log\n")
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "init")
	return f
}

func (f *fixture) req(name, branch string) PrepareRequest {
	return PrepareRequest{RepoPath: f.repo, Dir: filepath.Join(f.wts, name), Branch: branch, Owner: "daemon-1/agent-1"}
}

func mustPrepare(t *testing.T, f *fixture, r PrepareRequest) *Prepared {
	t.Helper()
	p, err := f.m.Prepare(bg, r)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// ---- path validation ----

func TestValidatePathRejectsDangerousPaths(t *testing.T) {
	root := env(t)
	home := filepath.Join(root, "home", "dev")
	if err := os.MkdirAll(filepath.Join(home, "code"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	linkToRoot := filepath.Join(root, "to-root")
	linkToHome := filepath.Join(root, "to-home")
	linkToUsr := filepath.Join(root, "to-usr-bin")
	for old, nw := range map[string]string{"/": linkToRoot, home: linkToHome, "/usr/bin": linkToUsr} {
		if err := os.Symlink(old, nw); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{
		"/", "/Users", "/home", "/usr", "/usr/bin", "/etc", "/tmp", "/private/tmp", "/var",
		home, filepath.Dir(home), linkToRoot, linkToHome, linkToUsr, "relative/path",
	} {
		if _, err := ValidatePath(p); !errors.Is(err, ErrUnsafePath) || !errors.Is(err, ErrWorkspace) {
			t.Errorf("%s: want ErrUnsafePath, got %v", p, err)
		}
	}
	if got, err := ValidatePath(filepath.Join(home, "code")); err != nil || got != filepath.Join(home, "code") {
		t.Fatalf("home subdir: %q %v", got, err)
	}
}

// Lesson 19: on macOS /tmp is /private/tmp; paths are compared canonically.
func TestValidatePathCanonicalizesTmp(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("/tmp", "agentd-l19-")
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(dir)
	got, err := ValidatePath(dir)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(dir)
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if runtime.GOOS == "darwin" && !strings.HasPrefix(got, "/private/tmp/") {
		t.Fatalf("not canonical: %q", got)
	}
	// A worktree target spelled through /tmp is still recognized as inside
	// the checkout spelled through /private/tmp.
	if _, err := targetPath("/tmp"); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("/tmp as target: %v", err)
	}
}

func TestPrepareRejectsWorktreeInsideCheckout(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := f.req("x", "agent/x")
	r.Dir = filepath.Join(f.repo, "wt")
	if _, err := f.m.Prepare(bg, r); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("got %v", err)
	}
}

func TestPrepareRejectsDotfilesRepoAtHome(t *testing.T) {
	root := env(t)
	home := filepath.Join(root, "home")
	proj := filepath.Join(home, "notes")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	git(t, home, "init", "-q", "-b", "main")
	m := newManager(Config{})
	_, err := m.Prepare(bg, PrepareRequest{RepoPath: proj, Dir: filepath.Join(root, "wt"), Branch: "b", Owner: "o"})
	if !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("got %v", err)
	}
}

func TestSubpath(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if err := os.Symlink("/", filepath.Join(f.repo, "escape")); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo, "add", "escape")
	git(t, f.repo, "commit", "-q", "-m", "link")
	r := f.req("sp", "agent/sp")
	r.Subpath = "sub"
	p := mustPrepare(t, f, r)
	if p.Workdir != filepath.Join(p.Dir, "sub") {
		t.Fatalf("workdir %q", p.Workdir)
	}
	// A bad subpath is rejected before anything is created, so the same
	// branch can be prepared again.
	r2 := f.req("sp2", "agent/sp2")
	r2.Subpath = "missing"
	if _, err := f.m.Prepare(bg, r2); !errors.Is(err, ErrBadSubpath) {
		t.Fatalf("missing subpath: %v", err)
	}
	r2.Subpath = "escape"
	if _, err := f.m.Prepare(bg, r2); !errors.Is(err, ErrBadSubpath) {
		t.Fatalf("symlink subpath: %v", err)
	}
	if _, err := os.Stat(r2.Dir); err == nil {
		t.Fatal("worktree created for a bad subpath")
	}
	r2.Subpath = "sub"
	mustPrepare(t, f, r2)
	for _, bad := range []string{"../x", "/abs", "missing", "escape", "a.txt"} {
		if _, err := effectiveWorkdir(p.Dir, bad); !errors.Is(err, ErrBadSubpath) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// ---- snapshot ----

func TestSnapshotCapturesStateWithoutTouchingUserRepo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, filepath.Join(f.repo, "a.txt"), "a2 staged\n")
	git(t, f.repo, "add", "a.txt")
	write(t, filepath.Join(f.repo, "b.txt"), "b2 unstaged\n")
	write(t, filepath.Join(f.repo, "new/c.txt"), "c untracked\n")
	write(t, filepath.Join(f.repo, "debug.log"), "ignored\n")
	git(t, f.repo, "stash", "list")

	idxPath := filepath.Join(f.repo, ".git", "index")
	idxBefore := read(t, idxPath)
	idxStat, _ := os.Stat(idxPath)
	headBefore := git(t, f.repo, "rev-parse", "HEAD")
	statusBefore := git(t, f.repo, "status", "--porcelain")
	refsBefore := git(t, f.repo, "for-each-ref", "refs/heads", "refs/stash")

	p := mustPrepare(t, f, f.req("snap", "agent/snap"))

	if got := read(t, filepath.Join(p.Dir, "a.txt")); got != "a2 staged\n" {
		t.Errorf("staged: %q", got)
	}
	if got := read(t, filepath.Join(p.Dir, "b.txt")); got != "b2 unstaged\n" {
		t.Errorf("unstaged: %q", got)
	}
	if got := read(t, filepath.Join(p.Dir, "new/c.txt")); got != "c untracked\n" {
		t.Errorf("untracked: %q", got)
	}
	if _, err := os.Stat(filepath.Join(p.Dir, "debug.log")); err == nil {
		t.Error("ignored file in snapshot")
	}
	if p.Snapshot == "" || p.Snapshot == headBefore || p.Baseline != p.Snapshot || p.Head != p.Snapshot {
		t.Fatalf("prepared %+v", p)
	}
	if parent := git(t, f.repo, "rev-parse", p.Snapshot+"^"); parent != headBefore {
		t.Errorf("snapshot parent %s, HEAD %s", parent, headBefore)
	}
	if ref := git(t, f.repo, "rev-parse", RefLocalState+"agent/snap"); ref != p.Snapshot {
		t.Errorf("local-state ref %s", ref)
	}
	if st := git(t, p.Dir, "status", "--porcelain"); st != "" {
		t.Errorf("worktree not clean: %q", st)
	}

	// The user's side is untouched.
	if read(t, idxPath) != idxBefore {
		t.Error("user index changed")
	}
	if st, _ := os.Stat(idxPath); !st.ModTime().Equal(idxStat.ModTime()) {
		t.Error("user index mtime changed")
	}
	if _, err := os.Stat(idxPath + ".lock"); err == nil {
		t.Error("index.lock left behind")
	}
	if got := git(t, f.repo, "rev-parse", "HEAD"); got != headBefore {
		t.Error("HEAD moved")
	}
	if got := git(t, f.repo, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("HEAD now %s", got)
	}
	if got := git(t, f.repo, "status", "--porcelain"); got != statusBefore {
		t.Errorf("status changed:\n%s\nvs\n%s", got, statusBefore)
	}
	refsAfter := git(t, f.repo, "for-each-ref", "refs/heads", "refs/stash")
	if want := refsBefore + "\n" + p.Snapshot + " commit\trefs/heads/agent/snap"; !strings.Contains(refsAfter, p.Snapshot+" commit\trefs/heads/agent/snap") || strings.Contains(refsAfter, "refs/stash") || len(refsAfter) != len(want) {
		t.Errorf("refs:\n%s", refsAfter)
	}
}

func TestSnapshotOfCleanCheckoutIsHead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := mustPrepare(t, f, f.req("clean", "agent/clean"))
	if head := git(t, f.repo, "rev-parse", "HEAD"); p.Baseline != head || p.Snapshot != head {
		t.Fatalf("baseline %s head %s", p.Baseline, head)
	}
}

func TestSnapshotOfUnbornRepo(t *testing.T) {
	t.Parallel()
	root := env(t)
	repo := filepath.Join(root, "repo")
	write(t, filepath.Join(repo, "x.txt"), "x\n")
	git(t, repo, "init", "-q", "-b", "main")
	m := newManager(Config{})
	p, err := m.Prepare(bg, PrepareRequest{RepoPath: repo, Dir: filepath.Join(root, "wt"), Branch: "agent/u", Owner: "o"})
	if err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(p.Dir, "x.txt")) != "x\n" {
		t.Fatal("untracked file missing")
	}
	if _, err := testGit.Run(bg, repo, "rev-parse", "--verify", "HEAD"); err == nil {
		t.Fatal("user HEAD born")
	}
}

// Lesson 16: copying the index with a fresh mtime makes a racily-clean entry
// look clean, so a same-size modification would vanish from the snapshot.
func TestSnapshotSeesSameSizeChangeLesson16(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	git(t, f.repo, "config", "core.trustctime", "false")
	git(t, f.repo, "config", "core.checkStat", "minimal")
	p := filepath.Join(f.repo, "a.txt")
	idx := filepath.Join(f.repo, ".git", "index")
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(p, past, past); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo, "update-index", "--refresh") // entry now records mtime=past
	write(t, p, "zz\n")                         // same size as "a1\n"
	if err := os.Chtimes(p, past, past); err != nil {
		t.Fatal(err)
	}
	// The user's index was written in the same second as the file change:
	// the entry is racily clean and only the index mtime tells git so.
	if err := os.Chtimes(idx, past, past); err != nil {
		t.Fatal(err)
	}
	idxBefore := read(t, idx)

	pr := mustPrepare(t, f, f.req("l16", "agent/l16"))
	if got := read(t, filepath.Join(pr.Dir, "a.txt")); got != "zz\n" {
		t.Fatalf("same-size change lost: %q", got)
	}
	if read(t, idx) != idxBefore {
		t.Fatal("user index changed")
	}
}

func TestSnapshotLimits(t *testing.T) {
	t.Parallel()
	t.Run("files", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.m = newManager(Config{MaxUntrackedFiles: 3})
		for i := range 4 {
			write(t, filepath.Join(f.repo, "u", string(rune('a'+i))), "x")
		}
		_, err := f.m.Prepare(bg, f.req("l", "agent/l"))
		var le *LimitError
		if !errors.As(err, &le) || !errors.Is(err, ErrSnapshotLimit) || !errors.Is(err, ErrWorkspace) {
			t.Fatalf("got %v", err)
		}
		if _, err := os.Stat(filepath.Join(f.wts, "l")); err == nil {
			t.Fatal("worktree created")
		}
		if _, err := testGit.Run(bg, f.repo, "rev-parse", "--verify", "refs/heads/agent/l"); err == nil {
			t.Fatal("branch created")
		}
	})
	t.Run("bytes", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.m = newManager(Config{MaxUntrackedBytes: 10})
		write(t, filepath.Join(f.repo, "big.bin"), strings.Repeat("x", 11))
		if _, err := f.m.Prepare(bg, f.req("l", "agent/l")); !errors.Is(err, ErrSnapshotLimit) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		if err := os.Symlink("/etc/hosts", filepath.Join(f.repo, "link")); err != nil {
			t.Fatal(err)
		}
		_, err := f.m.Prepare(bg, f.req("l", "agent/l"))
		var le *LimitError
		if !errors.As(err, &le) || le.Symlink != "link" {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("ignored files do not count", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.m = newManager(Config{MaxUntrackedFiles: 1})
		for i := range 5 {
			write(t, filepath.Join(f.repo, string(rune('a'+i))+".log"), "x")
		}
		mustPrepare(t, f, f.req("l", "agent/l"))
	})
}

func TestHiddenRefsSurviveGC(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, filepath.Join(f.repo, "a.txt"), "dirty\n")
	p := mustPrepare(t, f, f.req("gc", "agent/gc"))
	write(t, filepath.Join(p.Dir, "b.txt"), "left over\n")
	res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/gc", LeftoversKey: "run-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.Remove(bg, f.repo, p.Dir); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo, "branch", "-D", "agent/gc")
	git(t, f.repo, "reflog", "expire", "--expire=now", "--all")
	git(t, f.repo, "gc", "-q", "--prune=now")
	for _, c := range []string{p.Snapshot, res.Leftovers} {
		if _, err := testGit.Run(bg, f.repo, "cat-file", "-e", c+"^{commit}"); err != nil {
			t.Fatalf("%s pruned: %v", c, err)
		}
	}
	if got := git(t, f.repo, "show", res.LeftoversRef+":b.txt"); got != "left over" {
		t.Fatalf("leftovers content %q", got)
	}
}

// ---- branches and ownership ----

func TestBranchAdoptionRequiresOwner(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	first := mustPrepare(t, f, f.req("r1", "agent/x"))
	write(t, filepath.Join(first.Dir, "work.txt"), "w\n")
	git(t, first.Dir, "add", "work.txt")
	git(t, first.Dir, "commit", "-q", "-m", "agent work")
	res, err := f.m.Finalize(bg, FinalizeRequest{Dir: first.Dir, Branch: "agent/x", AutoCommit: true})
	if err != nil || !res.HasWork || res.AutoCommit != "" {
		t.Fatalf("finalize %+v %v", res, err)
	}
	if err := f.m.Remove(bg, f.repo, first.Dir); err != nil {
		t.Fatal(err)
	}

	// continue=false with work on the branch: refused, never reset.
	if _, err := f.m.Prepare(bg, f.req("r2", "agent/x")); !errors.Is(err, ErrBranchExists) {
		t.Fatalf("no continue: %v", err)
	}
	// continue=true by another owner: refused.
	other := f.req("r2", "agent/x")
	other.Continue, other.Owner = true, "daemon-2/agent-1"
	if _, err := f.m.Prepare(bg, other); !errors.Is(err, ErrOwnerMismatch) {
		t.Fatalf("other owner: %v", err)
	}
	// continue=true by the owner: adopted with the original baseline.
	again := f.req("r2", "agent/x")
	again.Continue = true
	p := mustPrepare(t, f, again)
	if !p.Adopted || p.Baseline != first.Baseline || p.Head != res.Head {
		t.Fatalf("adopt %+v", p)
	}
	if read(t, filepath.Join(p.Dir, "work.txt")) != "w\n" {
		t.Fatal("work missing")
	}
	// Same frozen directory, still present: reused.
	p2 := mustPrepare(t, f, again)
	if !p2.Reused || p2.Dir != p.Dir {
		t.Fatalf("reuse %+v", p2)
	}
	// Checked out at r2: a different directory cannot take it.
	third := f.req("r3", "agent/x")
	third.Continue = true
	if _, err := f.m.Prepare(bg, third); !errors.Is(err, ErrBranchCheckedOut) {
		t.Fatalf("checked out: %v", err)
	}
}

func TestBranchByNameAloneIsNeverAdopted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	git(t, f.repo, "branch", "agent/user")
	r := f.req("u", "agent/user")
	r.Continue = true
	if _, err := f.m.Prepare(bg, r); !errors.Is(err, ErrOwnerMismatch) {
		t.Fatalf("got %v", err)
	}
	r.Continue = false
	if _, err := f.m.Prepare(bg, r); !errors.Is(err, ErrBranchExists) {
		t.Fatalf("got %v", err)
	}
}

func TestContinueWithoutBranchCreatesIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := f.req("c", "agent/c")
	r.Continue = true
	if p := mustPrepare(t, f, r); p.Adopted {
		t.Fatal("adopted a missing branch")
	}
}

func TestOwnedBranchWithoutWorkIsRecreated(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := mustPrepare(t, f, f.req("a", "agent/a"))
	if err := f.m.Remove(bg, f.repo, p.Dir); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.repo, "a.txt"), "newer state\n")
	p2 := mustPrepare(t, f, f.req("a", "agent/a"))
	if p2.Baseline == p.Baseline || read(t, filepath.Join(p2.Dir, "a.txt")) != "newer state\n" {
		t.Fatalf("not recreated: %+v", p2)
	}
}

func TestPrepareFromBaseRef(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	git(t, f.repo, "update-ref", "refs/remotes/origin/develop", "HEAD")
	write(t, filepath.Join(f.repo, "a.txt"), "dirty\n")
	r := f.req("b", "agent/b")
	r.FromBaseRef, r.BaseRef = true, "develop"
	p := mustPrepare(t, f, r)
	if p.Baseline != git(t, f.repo, "rev-parse", "HEAD") || p.Snapshot != "" || read(t, filepath.Join(p.Dir, "a.txt")) != "a1\n" {
		t.Fatalf("%+v", p)
	}
	r = f.req("c", "agent/c")
	r.FromBaseRef, r.BaseRef = true, "nope"
	if _, err := f.m.Prepare(bg, r); !errors.Is(err, ErrBaseRef) {
		t.Fatalf("got %v", err)
	}
}

func TestPrepareRejectsBadInput(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, b := range []string{"", "-x", "a..b", "a b", "x.lock"} {
		if _, err := f.m.Prepare(bg, f.req("x", b)); !errors.Is(err, ErrBadBranch) {
			t.Errorf("%q: %v", b, err)
		}
	}
	write(t, filepath.Join(f.wts, "busy", "file"), "x")
	if _, err := f.m.Prepare(bg, f.req("busy", "agent/busy")); !errors.Is(err, ErrDirInUse) {
		t.Fatalf("busy dir: %v", err)
	}
	r := f.req("nr", "agent/nr")
	r.RepoPath = f.wts
	if _, err := f.m.Prepare(bg, r); !errors.Is(err, ErrNotRepo) {
		t.Fatalf("not a repo: %v", err)
	}
}

// ---- hooks and signing ----

func TestUserHooksAndSigningNeverRunOnInternalOps(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	marker := filepath.Join(f.root, "hook-ran")
	hooks := filepath.Join(f.repo, ".git", "hooks")
	for _, h := range []string{"pre-commit", "commit-msg", "post-checkout", "post-commit", "reference-transaction"} {
		write(t, filepath.Join(hooks, h), "#!/bin/sh\necho "+h+" >> "+marker+"\nexit 1\n")
		if err := os.Chmod(filepath.Join(hooks, h), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git(t, f.repo, "config", "commit.gpgsign", "true")
	git(t, f.repo, "config", "gpg.program", "false")
	write(t, filepath.Join(f.repo, "a.txt"), "dirty\n")

	p := mustPrepare(t, f, f.req("h", "agent/h"))
	write(t, filepath.Join(p.Dir, "b.txt"), "agent\n")
	if _, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/h", AutoCommit: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("hooks ran: %s", read(t, marker))
	}
}

// ---- finalize ----

func TestFinalizeAutoCommit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := mustPrepare(t, f, f.req("ac", "agent/ac"))
	write(t, filepath.Join(p.Dir, "CLAUDE.md"), "injected brief\n") // untracked, excluded
	write(t, filepath.Join(p.Dir, "b.txt"), "b changed\n")
	write(t, filepath.Join(p.Dir, "new.txt"), "new\n")
	if err := os.Remove(filepath.Join(p.Dir, "sub/s.txt")); err != nil {
		t.Fatal(err)
	}
	res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/ac", AutoCommit: true, Exclude: []string{"CLAUDE.md"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.AutoCommit == "" || res.Head != res.AutoCommit || !res.HasWork || res.Baseline != p.Baseline || res.LeftoversRef != "" || !res.HeadOnBranch {
		t.Fatalf("%+v", res)
	}
	files := git(t, f.repo, "diff", "--name-status", res.Baseline, res.Head)
	if files != "M\tb.txt\nA\tnew.txt\nD\tsub/s.txt" {
		t.Fatalf("diff:\n%s", files)
	}
	if st := git(t, p.Dir, "status", "--porcelain"); st != "?? CLAUDE.md" {
		t.Fatalf("status after auto-commit: %q", st)
	}
	// Nothing left: a second finalize is a no-op.
	res2, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/ac", AutoCommit: true, Exclude: []string{"CLAUDE.md"}})
	if err != nil || res2.AutoCommit != "" || res2.Head != res.Head {
		t.Fatalf("%+v %v", res2, err)
	}
}

// Lesson 17: injected files stay out of commits through skip-worktree, not
// through the (shared, user-owned) info/exclude.
func TestFinalizeKeepsSkipWorktreeFilesOutLesson17(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, filepath.Join(f.repo, "AGENTS.md"), "user agents\n")
	git(t, f.repo, "add", "AGENTS.md")
	git(t, f.repo, "commit", "-q", "-m", "agents")
	p := mustPrepare(t, f, f.req("sw", "agent/sw"))
	if err := testGit.SetSkipWorktree(bg, p.Dir, []string{"AGENTS.md"}, true); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(p.Dir, "AGENTS.md"), "user agents\n<!-- brief -->\n")
	write(t, filepath.Join(p.Dir, "a.txt"), "changed\n")
	res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/sw", AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := git(t, f.repo, "show", res.Head+":AGENTS.md"); got != "user agents" {
		t.Fatalf("brief committed: %q", got)
	}
	if flags := git(t, p.Dir, "ls-files", "-v", "AGENTS.md"); flags != "S AGENTS.md" {
		t.Fatalf("skip-worktree lost: %q", flags)
	}
}

// Finalize runs on every exit, cancellation included: a cancelled ctx must
// not prevent saving the agent's work.
func TestFinalizeIgnoresCancellation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := mustPrepare(t, f, f.req("cx", "agent/cx"))
	write(t, filepath.Join(p.Dir, "a.txt"), "work before cancel\n")
	ctx, cancel := context.WithCancel(bg)
	cancel()
	res, err := f.m.Finalize(ctx, FinalizeRequest{Dir: p.Dir, Branch: "agent/cx", LeftoversKey: "run-c"})
	if err != nil {
		t.Fatal(err)
	}
	if got := git(t, f.repo, "show", res.LeftoversRef+":a.txt"); got != "work before cancel" {
		t.Fatalf("%q", got)
	}
}

func TestFinalizeLeftovers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := mustPrepare(t, f, f.req("lo", "agent/lo"))
	write(t, filepath.Join(p.Dir, "a.txt"), "uncommitted\n")
	res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/lo", LeftoversKey: "run-7"})
	if err != nil {
		t.Fatal(err)
	}
	if res.LeftoversRef != RefLeftovers+"agent/lo/run-7" || res.Leftovers == "" || res.AutoCommit != "" || res.HasWork || res.Head != p.Baseline {
		t.Fatalf("%+v", res)
	}
	if got := git(t, f.repo, "show", res.LeftoversRef+":a.txt"); got != "uncommitted" {
		t.Fatalf("%q", got)
	}
	if parent := git(t, f.repo, "rev-parse", res.Leftovers+"^"); parent != p.Baseline {
		t.Fatal("leftovers parent")
	}
}

func TestFinalizeFailureKeepsWorktreeAndNamesPath(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := mustPrepare(t, f, f.req("ff", "agent/ff"))
	write(t, filepath.Join(p.Dir, "a.txt"), "x\n")
	lock := filepath.Join(f.repo, ".git", "refs", "heads", "agent", "ff.lock")
	write(t, lock, "")
	_, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/ff", AutoCommit: true})
	if err == nil || !errors.Is(err, ErrWorkspace) || !strings.Contains(err.Error(), p.Dir) {
		t.Fatalf("got %v", err)
	}
	if read(t, filepath.Join(p.Dir, "a.txt")) != "x\n" {
		t.Fatal("worktree lost")
	}
}

func TestFinalizeDetachedHeadGoesToLeftovers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := mustPrepare(t, f, f.req("dh", "agent/dh"))
	git(t, p.Dir, "checkout", "-q", "--detach")
	write(t, filepath.Join(p.Dir, "a.txt"), "x\n")
	res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/dh", AutoCommit: true, LeftoversKey: "r"})
	if err != nil {
		t.Fatal(err)
	}
	if res.HeadOnBranch || res.AutoCommit != "" || res.LeftoversRef == "" {
		t.Fatalf("%+v", res)
	}
}

// ---- remove ----

func TestRemove(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := mustPrepare(t, f, f.req("rm", "agent/rm"))
	write(t, filepath.Join(p.Dir, "dirty.txt"), "x")

	if err := f.m.Remove(bg, f.repo, f.repo); !errors.Is(err, ErrNotLinkedWorktree) {
		t.Fatalf("main worktree: %v", err)
	}
	stranger := filepath.Join(f.wts, "stranger")
	write(t, filepath.Join(stranger, "keep.txt"), "mine")
	if err := f.m.Remove(bg, f.repo, stranger); !errors.Is(err, ErrNotLinkedWorktree) {
		t.Fatalf("stranger: %v", err)
	}
	if read(t, filepath.Join(stranger, "keep.txt")) != "mine" {
		t.Fatal("stranger deleted")
	}

	// The user's own linked worktree is never removed.
	own := filepath.Join(f.root, "own-wt")
	git(t, f.repo, "worktree", "add", "-q", own, "-b", "own-branch")
	write(t, filepath.Join(own, "wip.txt"), "uncommitted")
	if err := f.m.Remove(bg, f.repo, own); !errors.Is(err, ErrNotLinkedWorktree) {
		t.Fatalf("user worktree: %v", err)
	}
	if read(t, filepath.Join(own, "wip.txt")) != "uncommitted" {
		t.Fatal("user worktree deleted")
	}

	if err := f.m.Remove(bg, f.repo, p.Dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.Dir); err == nil {
		t.Fatal("worktree still there")
	}
	if strings.Contains(git(t, f.repo, "worktree", "list"), p.Dir) {
		t.Fatal("still registered")
	}
	if err := f.m.Remove(bg, f.repo, p.Dir); err != nil {
		t.Fatalf("idempotent: %v", err)
	}
	if read(t, filepath.Join(f.repo, "a.txt")) != "a1\n" {
		t.Fatal("user checkout touched")
	}
	// The branch is the user's work product: it stays.
	git(t, f.repo, "rev-parse", "--verify", "refs/heads/agent/rm")

	// Registered but already deleted: only its registration goes, and the
	// user's other stale worktrees are not pruned.
	p2 := mustPrepare(t, f, f.req("gone", "agent/gone"))
	userWt := filepath.Join(f.root, "user-wt")
	git(t, f.repo, "worktree", "add", "-q", userWt, "-b", "user-branch")
	for _, d := range []string{p2.Dir, userWt} {
		if err := os.RemoveAll(d); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.m.Remove(bg, f.repo, p2.Dir); err != nil {
		t.Fatal(err)
	}
	list := git(t, f.repo, "worktree", "list", "--porcelain")
	if strings.Contains(list, p2.Dir) || !strings.Contains(list, userWt) {
		t.Fatalf("list:\n%s", list)
	}
}

func TestReleaseBranch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := mustPrepare(t, f, f.req("rel", "agent/rel"))
	if err := f.m.Remove(bg, f.repo, p.Dir); err != nil {
		t.Fatal(err)
	}
	if err := f.m.ReleaseBranch(bg, f.repo, "agent/rel"); err != nil {
		t.Fatal(err)
	}
	if out := git(t, f.repo, "for-each-ref", "refs/agentd/"); out != "" {
		t.Fatalf("refs left: %s", out)
	}
	git(t, f.repo, "rev-parse", "--verify", "refs/heads/agent/rel")
}

// ---- locking ----

func TestLockExcludesAcrossOpens(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	unlock, err := lockCommonDir(bg, dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(bg, 100*time.Millisecond)
	defer cancel()
	if _, err := lockCommonDir(ctx, dir); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second lock: %v", err)
	}
	got := make(chan error, 1)
	go func() {
		u, err := lockCommonDir(bg, dir)
		if err == nil {
			u()
		}
		got <- err
	}()
	time.Sleep(50 * time.Millisecond)
	unlock()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentPrepares(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, filepath.Join(f.repo, "a.txt"), "dirty\n")
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := string(rune('a' + i))
			_, errs[i] = f.m.Prepare(bg, f.req(name, "agent/"+name))
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("%d: %v", i, err)
		}
	}
	if n := strings.Count(git(t, f.repo, "worktree", "list"), "\n"); n != 6 {
		t.Fatalf("worktrees: %d", n+1)
	}
	if _, err := os.Stat(filepath.Join(f.repo, ".git", "index.lock")); err == nil {
		t.Fatal("index.lock left")
	}
	if !bytes.Contains([]byte(git(t, f.repo, "status", "--porcelain")), []byte("a.txt")) {
		t.Fatal("user state changed")
	}
}

// ---- baseline lost ----

// dirtyFixture is a fixture whose developer has uncommitted edits, so the
// baseline is a snapshot commit on top of their HEAD.
func dirtyFixture(t *testing.T, name, branch string) (*fixture, *Prepared) {
	t.Helper()
	f := newFixture(t)
	write(t, filepath.Join(f.repo, "a.txt"), "developer edit\n")
	p := mustPrepare(t, f, f.req(name, branch))
	if p.Snapshot == "" || p.Snapshot == git(t, f.repo, "rev-parse", "HEAD") {
		t.Fatalf("precondition: snapshot %q should differ from the user's HEAD", p.Snapshot)
	}
	return f, p
}

func assertBaselineLost(t *testing.T, f *fixture, res *Result, wantRef string) {
	t.Helper()
	if !res.BaselineLost || !res.HasWork || res.Deliverable() || res.BaselineLostRef != wantRef {
		t.Fatalf("%+v", res)
	}
	if got := git(t, f.repo, "rev-parse", res.BaselineLostRef); got != res.Head {
		t.Fatalf("baseline-lost ref = %s, want head %s", got, res.Head)
	}
	err := res.BaselineErr()
	if !errors.Is(err, ErrBaselineLost) || !errors.Is(err, ErrWorkspace) || !strings.Contains(err.Error(), wantRef) {
		t.Fatalf("BaselineErr = %v", err)
	}
	// The baseline is still pinned: the developer's edits are recoverable.
	if got := git(t, f.repo, "show", res.Baseline+":a.txt"); got != "developer edit" {
		t.Fatalf("baseline a.txt = %q", got)
	}
}

func TestFinalizeBaselineLostAfterReset(t *testing.T) {
	t.Parallel()
	f, p := dirtyFixture(t, "rs", "agent/rs")
	// The agent resets below the snapshot, dropping the developer's edit,
	// and commits on top.
	git(t, p.Dir, "reset", "-q", "--hard", "HEAD~1")
	write(t, filepath.Join(p.Dir, "b.txt"), "agent\n")
	git(t, p.Dir, "commit", "-q", "-am", "agent work")
	write(t, filepath.Join(p.Dir, "wip.txt"), "uncommitted\n")
	res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/rs", LeftoversKey: "run-1"})
	if err != nil {
		t.Fatal(err)
	}
	assertBaselineLost(t, f, res, RefLeftovers+"agent/rs/run-1-baseline-lost")
	// The uncommitted-work leftovers keep their own ref.
	if res.LeftoversRef != RefLeftovers+"agent/rs/run-1" || git(t, f.repo, "show", res.LeftoversRef+":wip.txt") != "uncommitted" {
		t.Fatalf("leftovers: %+v", res)
	}
}

func TestFinalizeBaselineLostAfterRebase(t *testing.T) {
	t.Parallel()
	f, p := dirtyFixture(t, "rb", "agent/rb")
	write(t, filepath.Join(p.Dir, "b.txt"), "agent\n")
	git(t, p.Dir, "commit", "-q", "-am", "agent work")
	// Rebase the agent's commit onto the user's HEAD, dropping the snapshot.
	git(t, p.Dir, "rebase", "-q", "--onto", p.Snapshot+"^", p.Snapshot)
	res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/rb", AutoCommit: true, LeftoversKey: "run-2"})
	if err != nil {
		t.Fatal(err)
	}
	assertBaselineLost(t, f, res, RefLeftovers+"agent/rb/run-2-baseline-lost")
	if got := git(t, f.repo, "show", res.Head+":a.txt"); got != "a1" {
		t.Fatalf("precondition: the rebased branch should revert the edit, a.txt = %q", got)
	}
}

func TestFinalizeBaselineKept(t *testing.T) {
	t.Parallel()
	f, p := dirtyFixture(t, "ok", "agent/ok")
	// No work: not deliverable, not lost.
	res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/ok", LeftoversKey: "r0"})
	if err != nil || res.HasWork || res.BaselineLost || res.Deliverable() || res.BaselineErr() != nil {
		t.Fatalf("%+v %v", res, err)
	}
	// Commits on top of the baseline: deliverable.
	write(t, filepath.Join(p.Dir, "b.txt"), "agent\n")
	git(t, p.Dir, "commit", "-q", "-am", "agent work")
	write(t, filepath.Join(p.Dir, "c.txt"), "more\n")
	res, err = f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/ok", AutoCommit: true, LeftoversKey: "r1"})
	if err != nil || !res.HasWork || res.BaselineLost || res.BaselineLostRef != "" || !res.Deliverable() || res.BaselineErr() != nil {
		t.Fatalf("%+v %v", res, err)
	}
	if refs := git(t, f.repo, "for-each-ref", "--format=%(refname)", RefLeftovers); refs != "" {
		t.Fatalf("unexpected leftovers refs: %s", refs)
	}
}

// ---- stale registrations ----

// rawFixture is like newFixture but with the temp root as given by the test
// framework, not canonicalized (on macOS /var is a symlink to /private/var):
// a deleted worktree must still be recognized.
func rawFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{root: root, repo: filepath.Join(root, "repo"), wts: filepath.Join(root, "wt"), m: newManager(Config{})}
	for _, d := range []string{f.repo, f.wts} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git(t, f.repo, "init", "-q", "-b", "main")
	write(t, filepath.Join(f.repo, "a.txt"), "a1\n")
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "init")
	return f
}

func TestPrepareDropsOurStaleRegistration(t *testing.T) {
	t.Parallel()
	f := rawFixture(t)
	userWt := filepath.Join(f.wts, "user")
	git(t, f.repo, "worktree", "add", "-q", userWt, "-b", "user-branch")

	// Same directory: the worktree was deleted by hand, then the run
	// continues the branch in the same place.
	r := f.req("same", "agent/same")
	p := mustPrepare(t, f, r)
	write(t, filepath.Join(p.Dir, "x.txt"), "x\n")
	if _, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: r.Branch, AutoCommit: true}); err != nil {
		t.Fatal(err)
	}
	// Other directory: deleted, and the branch is continued elsewhere.
	o := f.req("first", "agent/moved")
	po := mustPrepare(t, f, o)
	for _, d := range []string{p.Dir, po.Dir, userWt} {
		if err := os.RemoveAll(d); err != nil {
			t.Fatal(err)
		}
	}

	r.Continue = true
	p2, err := f.m.Prepare(bg, r)
	if err != nil {
		t.Fatal(err)
	}
	if p2.Reused || !p2.Adopted || read(t, filepath.Join(p2.Dir, "x.txt")) != "x\n" {
		t.Fatalf("same dir: %+v", p2)
	}
	o.Continue, o.Dir = true, filepath.Join(f.wts, "second")
	if _, err := f.m.Prepare(bg, o); err != nil {
		t.Fatalf("other dir: %v", err)
	}

	// The user's own stale worktree (no marker) is never unregistered, even
	// when it sits where a run wants its worktree.
	u := f.req("user", "agent/u")
	if _, err := f.m.Prepare(bg, u); !errors.Is(err, ErrDirInUse) {
		t.Fatalf("user stale worktree: %v", err)
	}
	if !strings.Contains(git(t, f.repo, "worktree", "list", "--porcelain"), "branch refs/heads/user-branch") {
		t.Fatal("the user's stale worktree was unregistered")
	}
}
