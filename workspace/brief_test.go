//go:build unix

package workspace

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dursofabio/agent-daemon/workspace/inject"
	"github.com/dursofabio/agent-daemon/workspace/worktree"
)

// commitSymlinkedBrief commits AGENTS.md (CRLF, no final newline) at
// <dir>/AGENTS.md and a symlink <linkDir>/CLAUDE.md pointing at it.
func commitSymlinkedBrief(t *testing.T, repo, linkDir, target string) string {
	t.Helper()
	const shared = "# Shared rules\r\n\r\nNo trailing newline"
	write(t, filepath.Join(repo, "AGENTS.md"), shared)
	if err := os.Symlink(target, filepath.Join(repo, linkDir, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "shared rules")
	return shared
}

// A CLAUDE.md that links to AGENTS.md is followed: the target gets the
// block, the link stays a link, and the branch keeps the user's bytes
// (lesson 17: skip-worktree on the target).
func TestSymlinkedBriefFile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, subpath, linkDir, target string }{
		{"root", "", "", "AGENTS.md"},
		{"subpath linking to the worktree root", "sub", "sub", "../AGENTS.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			shared := commitSymlinkedBrief(t, f.repo, tc.linkDir, tc.target)
			before := userState(t, f.repo)
			m := f.manager(t)
			var opts []opt
			if tc.subpath != "" {
				opts = append(opts, withSubpath(tc.subpath))
			}
			r := mustPrepare(t, m, assignment(opts...))
			link := filepath.Join(r.Workdir, "CLAUDE.md")
			wt := r.Dir.Workdir()

			if got := read(t, link); !strings.HasPrefix(got, shared) || !strings.Contains(got, inject.BeginMarker) {
				t.Fatalf("the brief is not visible through the link: %q", got)
			}
			if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Fatal("the link was replaced")
			}
			if flags := git(t, wt, "ls-files", "-v", "AGENTS.md"); !strings.HasPrefix(flags, "S ") {
				t.Fatalf("no skip-worktree on the target: %q", flags)
			}
			orig := git(t, f.repo, "rev-parse", "main:AGENTS.md")
			write(t, filepath.Join(r.Workdir, "feature.txt"), "feature\n")
			git(t, r.Workdir, "add", "-A")
			git(t, r.Workdir, "commit", "-q", "-m", "agent work")
			if got := git(t, wt, "rev-parse", "HEAD:AGENTS.md"); got != orig {
				t.Fatal("the agent's commit carries the brief block")
			}

			out, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := read(t, filepath.Join(wt, "AGENTS.md")); got != shared {
				t.Fatalf("AGENTS.md not restored byte-exact: %q", got)
			}
			if got, _ := os.Readlink(link); got != tc.target {
				t.Fatalf("link now points at %q", got)
			}
			br := "refs/heads/" + out.Branch
			if got := git(t, f.repo, "rev-parse", br+":AGENTS.md"); got != orig {
				t.Fatal("branch AGENTS.md differs from the user's")
			}
			assertClean(t, f.repo, br, "")
			if flags := git(t, wt, "ls-files", "-v", "AGENTS.md", path.Join(tc.linkDir, "CLAUDE.md")); strings.Contains(flags, "S ") {
				t.Fatalf("skip-worktree left: %q", flags)
			}
			if st := git(t, wt, "status", "--porcelain"); st != "" {
				t.Fatalf("worktree not clean: %q", st)
			}
			if after := userState(t, f.repo); after != before {
				t.Fatalf("user checkout changed:\nbefore %s\nafter  %s", before, after)
			}
		})
	}
}

// A symlink leading outside the worktree is refused: nothing is written
// there and Prepare unwinds with a workspace error.
func TestSymlinkedBriefOutsideIsRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	outside := filepath.Join(f.root, "elsewhere.md")
	write(t, outside, "not yours\n")
	if err := os.Symlink(outside, filepath.Join(f.repo, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "link")
	m := f.manager(t)
	_, err := m.Prepare(bg, input(assignment()))
	if err == nil || !errors.Is(err, ErrWorkspace) || !IsWorkspaceError(err) || !strings.Contains(err.Error(), "outside the worktree") {
		t.Fatalf("err = %v", err)
	}
	if read(t, outside) != "not yours\n" {
		t.Fatal("wrote outside the worktree")
	}
	if des, _ := os.ReadDir(filepath.Join(f.root, "tmp")); len(des) != 0 {
		t.Fatalf("TMPDIR left after a failed prepare: %v", des)
	}
}

// The agent's own edits to the brief file are its work: they reach the
// branch, our block never does.
func TestAgentEditsToBriefFileAreKept(t *testing.T) {
	t.Parallel()
	const userClaude = "# Team rules\n\nBe kind.\n"
	const edited = "# Team rules\n\nBe kind.\nAlso: run the linter.\n"
	for _, tc := range []struct {
		name    string
		tracked bool // the repo has a CLAUDE.md
		bypass  bool // the agent clears skip-worktree and commits our block
		auto    bool
	}{
		{"tracked, auto-commit", true, false, true},
		{"tracked, leftovers", true, false, false},
		{"tracked, agent commits the block", true, true, false},
		{"created, auto-commit", false, false, true},
		{"created, agent commits the block", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.tracked {
				write(t, filepath.Join(f.repo, "CLAUDE.md"), userClaude)
				git(t, f.repo, "add", "CLAUDE.md")
				git(t, f.repo, "commit", "-q", "-m", "rules")
			}
			m := f.manager(t)
			r := mustPrepare(t, m, assignment())
			p := filepath.Join(r.Workdir, "CLAUDE.md")
			cur := read(t, p)
			var want string
			if tc.tracked {
				// Inserted above our block, which stays intact.
				write(t, p, strings.Replace(cur, "Be kind.\n", "Be kind.\nAlso: run the linter.\n", 1))
				want = edited
			} else {
				write(t, p, cur+"\n## Notes from the agent\n")
				want = "## Notes from the agent\n"
			}
			if tc.bypass {
				if tc.tracked {
					git(t, r.Workdir, "update-index", "--no-skip-worktree", "CLAUDE.md")
				}
				git(t, r.Workdir, "add", "CLAUDE.md")
				git(t, r.Workdir, "commit", "-q", "-m", "agent edits rules")
				if !strings.Contains(git(t, r.Workdir, "show", "HEAD:CLAUDE.md"), inject.BeginMarker) {
					t.Fatal("precondition: the agent committed our block")
				}
			}

			out, err := r.Finalize(bg, FinalizeOptions{AutoCommit: tc.auto})
			if err != nil {
				t.Fatal(err)
			}
			if got := read(t, p); got != want {
				t.Fatalf("workdir CLAUDE.md = %q, want %q", got, want)
			}
			if len(out.InjectConflicts) != 0 {
				t.Fatalf("conflicts %+v", out)
			}
			if tc.bypass && out.Cleanup == "" {
				t.Fatalf("our committed block was not scrubbed: %+v", out)
			}
			br := "refs/heads/" + out.Branch
			assertClean(t, f.repo, br, "")
			if tc.auto || tc.bypass {
				if got := git(t, f.repo, "cat-file", "blob", br+":CLAUDE.md") + "\n"; got != want {
					t.Fatalf("branch CLAUDE.md = %q, want %q", got, want)
				}
			}
			if !tc.auto && !tc.bypass {
				if out.LeftoversRef == "" || git(t, f.repo, "cat-file", "blob", out.LeftoversRef+":CLAUDE.md")+"\n" != want {
					t.Fatalf("the agent's edit is not in the leftovers: %+v", out)
				}
				assertClean(t, f.repo, out.LeftoversRef, "")
			}
			if tc.auto {
				if st := git(t, r.Workdir, "status", "--porcelain"); st != "" {
					t.Fatalf("worktree not clean: %q", st)
				}
			}
		})
	}
}

// When the agent edited our block itself, the block cannot be taken out
// exactly: the original is restored and the agent's version is saved under
// a hidden ref, reported in the Outcome.
func TestEditedBlockIsSavedInRef(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, filepath.Join(f.repo, "CLAUDE.md"), "user rules\n")
	git(t, f.repo, "add", "CLAUDE.md")
	git(t, f.repo, "commit", "-q", "-m", "rules")
	m := f.manager(t)
	r := mustPrepare(t, m, assignment())
	p := filepath.Join(r.Workdir, "CLAUDE.md")
	agent := strings.Replace(read(t, p), "Follow the team rules.", "Follow my own rules.", 1) + "agent line\n"
	write(t, p, agent)

	out, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, p); got != "user rules\n" {
		t.Fatalf("original not restored: %q", got)
	}
	if len(out.InjectConflicts) != 1 || out.InjectConflicts[0] != "CLAUDE.md" || out.InjectConflictsRef == "" {
		t.Fatalf("outcome %+v", out)
	}
	if !strings.HasSuffix(out.InjectConflictsRef, assignment().Run.ID+"-inject-conflicts") {
		t.Fatalf("ref %s", out.InjectConflictsRef)
	}
	if got := git(t, f.repo, "cat-file", "blob", out.InjectConflictsRef+":CLAUDE.md") + "\n"; got != agent {
		t.Fatalf("saved version %q", got)
	}
	if parent := git(t, f.repo, "rev-parse", out.InjectConflictsRef+"^"); parent != out.Head {
		t.Fatalf("conflicts commit parent %s, want the branch head %s", parent, out.Head)
	}
	assertClean(t, f.repo, "refs/heads/"+out.Branch, "")
	if c, _ := inject.Conflicts(r.Dir.StateDir()); len(c) != 0 {
		t.Fatal("saved copies not cleared after the ref was written")
	}
}

// After a crash, Startup restores the original and keeps the agent's
// version of an edited block in a hidden ref.
func TestEditedBlockSavedAtStartup(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, filepath.Join(f.repo, "CLAUDE.md"), "user rules\n")
	git(t, f.repo, "add", "CLAUDE.md")
	git(t, f.repo, "commit", "-q", "-m", "rules")
	m := f.manager(t)
	r := mustPrepare(t, m, assignment())
	p := filepath.Join(r.Workdir, "CLAUDE.md")
	agent := strings.Replace(read(t, p), "Follow the team rules.", "Mine.", 1)
	write(t, p, agent)
	if err := r.lease.Release(); err != nil { // the daemon dies without Finalize
		t.Fatal(err)
	}
	if err := m.Startup(bg); err != nil {
		t.Fatal(err)
	}
	if got := read(t, p); got != "user rules\n" {
		t.Fatalf("original not restored: %q", got)
	}
	refs := git(t, f.repo, "for-each-ref", "--format=%(refname)", worktree.RefLeftovers)
	var conflicts string
	for _, x := range strings.Split(refs, "\n") {
		if strings.HasSuffix(x, "-inject-conflicts") {
			conflicts = x
		}
	}
	if !strings.Contains(conflicts, "/"+assignment().Run.ID+"-recovered-") {
		t.Fatalf("no conflicts ref among %q", refs)
	}
	if got := git(t, f.repo, "cat-file", "blob", conflicts+":CLAUDE.md") + "\n"; got != agent {
		t.Fatalf("saved version %q", got)
	}
	if c, _ := inject.Conflicts(r.Dir.StateDir()); len(c) != 0 {
		t.Fatal("saved copies not cleared")
	}
}
