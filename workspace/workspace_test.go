//go:build unix

package workspace

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/drivers"
	"github.com/dursofabio/agent-daemon/workspace/assets"
	"github.com/dursofabio/agent-daemon/workspace/gc"
	"github.com/dursofabio/agent-daemon/workspace/gitx"
	"github.com/dursofabio/agent-daemon/workspace/inject"
	"github.com/dursofabio/agent-daemon/workspace/layout"
	"github.com/dursofabio/agent-daemon/workspace/worktree"
)

var bg = context.Background()

// testEnv isolates git from the developer's configuration (through
// gitx.Options.Env, so tests may run in parallel).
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

const (
	daemonID  = "daemon-1"
	runToken  = "rnt_s3cr3t-t0ken-value"
	briefText = "# Agent brief\n\nFollow the team rules.\n"
	scopeID   = "01936f4e-8a1b-7c3d-9e2f-0a1b2c3d4e5f"
	subjectID = "01936f4e-8a1b-7c3d-9e2f-aaaabbbbcccc"
	crashEnv  = "AGENTD_WS_CRASH_HELPER"
)

func TestMain(m *testing.M) {
	if os.Getenv(crashEnv) != "" {
		os.Exit(crashHelper())
	}
	os.Exit(m.Run())
}

// ---- fixtures ----

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := testGit.Run(bg, dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func write(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// skillTGZ is deterministic (fixed order, zero times), so the crash helper
// process serves the same digest.
var skillTGZ = func() []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range [][2]string{
		{"my-skill/SKILL.md", "---\nname: my-skill\n---\nDo it well.\n"},
		{"my-skill/scripts/run.sh", "#!/bin/sh\necho ok\n"},
	} {
		_ = tw.WriteHeader(&tar.Header{Name: e[0], Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(e[1]))})
		_, _ = tw.Write([]byte(e[1]))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}()

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type fakeFetcher struct{ blobs map[string][]byte }

func (f fakeFetcher) Fetch(_ context.Context, d string) (io.ReadCloser, error) {
	b, ok := f.blobs[d]
	if !ok {
		return nil, errors.New("404 not found")
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

type fixture struct {
	root, repo, runs string
	now              time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := canon(t.TempDir())
	f := &fixture{root: root, repo: filepath.Join(root, "repo"), runs: filepath.Join(root, "runs"), now: time.Now()}
	initRepo(t, f.repo)
	if err := os.MkdirAll(filepath.Join(root, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func initRepo(t *testing.T, repo string) {
	t.Helper()
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q", "-b", "main")
	write(t, filepath.Join(repo, "a.txt"), "a1\n")
	write(t, filepath.Join(repo, "b.txt"), "b1\n")
	write(t, filepath.Join(repo, "sub/s.txt"), "s1\n")
	write(t, filepath.Join(repo, ".gitignore"), "*.log\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "init")
}

func (f *fixture) config() Config {
	return Config{
		Root:          f.runs,
		Git:           testGit,
		SkillCacheDir: filepath.Join(f.root, "skills"),
		Fetcher:       fakeFetcher{blobs: map[string][]byte{sha(skillTGZ): skillTGZ}},
		Repos:         map[string]string{"app": f.repo},
		DaemonID:      daemonID,
		TempRoot:      filepath.Join(f.root, "tmp"),
		Now:           func() time.Time { return f.now },
	}
}

func (f *fixture) manager(t *testing.T) *Manager {
	t.Helper()
	m, err := New(f.config())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

type opt func(*arp.RunAssignment)

func withContinue(a *arp.RunAssignment) { a.Workspace.Branch.Continue = true }
func withAgent(id string) opt           { return func(a *arp.RunAssignment) { a.Agent.ID = id } }
func withRun(id string) opt             { return func(a *arp.RunAssignment) { a.Run.ID = id } }
func withSubpath(p string) opt          { return func(a *arp.RunAssignment) { a.Workspace.Subpath = &p } }

func assignment(opts ...opt) *arp.RunAssignment {
	key := "ACME-42"
	a := &arp.RunAssignment{
		Run: arp.AssignedRun{ID: "01936f4e-0000-7000-8000-000000000001", Attempt: 1, DispatchToken: "dt",
			Subject: arp.Subject{Type: "story", ID: subjectID, Key: &key}},
		RunToken: arp.RunToken{Value: runToken},
		Agent:    arp.Agent{ID: "agent-1", Provider: "claude"},
		Prompt:   "do the thing",
		Brief:    arp.Brief{Content: briefText, SHA256: sha([]byte(briefText))},
		Skills:   []arp.Skill{{Name: "my-skill", SHA256: sha(skillTGZ)}},
		MCPServers: []arp.MCPServer{{Name: "app", Transport: "http", URL: "https://app.example.invalid/mcp",
			Headers: map[string]string{"Authorization": "Bearer " + arp.RunTokenPlaceholder}}},
		Workspace: arp.Workspace{Mode: arp.ModeLocalWorktree, Repos: []arp.Repo{{Key: "app", URL: "https://example.invalid/app.git"}},
			PrimaryRepo: "app", Branch: arp.Branch{Name: "agent/claude/ACME-42"}},
	}
	for _, o := range opts {
		o(a)
	}
	return a
}

func input(a *arp.RunAssignment) PrepareInput {
	return PrepareInput{Assignment: a, Scope: layout.Scope{Name: "Acme", ID: scopeID},
		BriefFile: "CLAUDE.md", SkillsDir: assets.ClaudeSkillsDir}
}

func mustPrepare(t *testing.T, m *Manager, a *arp.RunAssignment) *Run {
	t.Helper()
	r, err := m.Prepare(bg, input(a))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// userState captures everything of the developer's checkout that must never
// change: index bytes and mtime, HEAD, status, CLAUDE.md, stash.
func userState(t *testing.T, repo string) string {
	t.Helper()
	var b strings.Builder
	idx := filepath.Join(repo, ".git", "index")
	data, _ := os.ReadFile(idx)
	fi, _ := os.Stat(idx)
	fmt.Fprintf(&b, "index %s %v\n", sha(data), fi.ModTime().UnixNano())
	fmt.Fprintf(&b, "HEAD %s %s\n", read(t, filepath.Join(repo, ".git", "HEAD")), git(t, repo, "rev-parse", "HEAD"))
	fmt.Fprintf(&b, "status %q\n", git(t, repo, "status", "--porcelain=v1", "-uall"))
	claude, _ := os.ReadFile(filepath.Join(repo, "CLAUDE.md"))
	fmt.Fprintf(&b, "CLAUDE.md %q\n", claude)
	fmt.Fprintf(&b, "stash %q\n", git(t, repo, "stash", "list"))
	fmt.Fprintf(&b, "a.txt %q\n", read(t, filepath.Join(repo, "a.txt")))
	return b.String()
}

func treeFiles(t *testing.T, dir, rev string) []string {
	t.Helper()
	out := git(t, dir, "ls-tree", "-r", "--full-tree", "--name-only", rev)
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// assertClean checks that a tree carries none of the daemon's files: no
// skills, nothing with the brief block (an injected CLAUDE.md has it), no
// run token.
func assertClean(t *testing.T, dir, rev, prefix string) {
	t.Helper()
	for _, f := range treeFiles(t, dir, rev) {
		if strings.HasPrefix(strings.TrimPrefix(f, prefix), ".claude/") || strings.HasPrefix(f, ".claude/") {
			t.Errorf("%s carries injected file %s", rev, f)
		}
		content := git(t, dir, "cat-file", "blob", rev+":"+f)
		if strings.Contains(content, inject.BeginMarker) || strings.Contains(content, runToken) {
			t.Errorf("%s:%s carries the brief block or the run token", rev, f)
		}
	}
}

// leftoversRef finds the single leftovers ref of a settle pass.
func leftoversRef(t *testing.T, repo, branch, runID, why string) string {
	t.Helper()
	out := git(t, repo, "for-each-ref", "--format=%(refname)", worktree.RefLeftovers+branch+"/")
	var found []string
	for _, r := range strings.Split(out, "\n") {
		if strings.HasPrefix(r, worktree.RefLeftovers+branch+"/"+runID+"-"+why+"-") {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		t.Fatalf("leftovers refs for %s-%s: %q", runID, why, out)
	}
	return found[0]
}

// ---- tests ----

func TestEndToEndAutoCommit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, filepath.Join(f.repo, "a.txt"), "a-dirty\n") // the developer's uncommitted work
	before := userState(t, f.repo)
	m := f.manager(t)
	if err := m.Startup(bg); err != nil {
		t.Fatal(err)
	}

	r := mustPrepare(t, m, assignment())
	wd := r.Workdir
	if got := read(t, filepath.Join(wd, "a.txt")); got != "a-dirty\n" {
		t.Fatalf("snapshot not carried into the worktree: a.txt = %q", got)
	}
	if !strings.Contains(read(t, filepath.Join(wd, "CLAUDE.md")), inject.BeginMarker) {
		t.Fatal("brief not injected")
	}
	if !exists(filepath.Join(wd, ".claude/skills/my-skill/SKILL.md")) || !exists(filepath.Join(wd, ".claude/skills/my-skill/scripts/run.sh")) {
		t.Fatal("skill not installed")
	}
	if r.MCPConfigFile == "" || !exists(r.MCPConfigFile) {
		t.Fatal("no MCP config file")
	}

	// The agent works without committing.
	write(t, filepath.Join(wd, "b.txt"), "b2\n")
	write(t, filepath.Join(wd, "new.txt"), "new\n")

	out, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	if out.Branch != "agent/claude/ACME-42" || !out.HasWork || out.AutoCommit == "" || out.Head != out.AutoCommit || out.Cleanup != "" {
		t.Fatalf("outcome %+v", out)
	}
	br := "refs/heads/" + out.Branch
	if got := git(t, f.repo, "show", br+":b.txt"); got != "b2" {
		t.Fatalf("b.txt on branch = %q", got)
	}
	if got := git(t, f.repo, "show", br+":new.txt"); got != "new" {
		t.Fatalf("new.txt on branch = %q", got)
	}
	assertClean(t, f.repo, br, "")
	// The agent's diff is only its own work.
	if diff := git(t, f.repo, "diff", "--name-only", out.Baseline, br); diff != "b.txt\nnew.txt" {
		t.Fatalf("baseline..branch = %q", diff)
	}
	for _, p := range []string{"CLAUDE.md", ".claude"} {
		if exists(filepath.Join(wd, p)) {
			t.Errorf("%s left in the workdir", p)
		}
	}
	if st := git(t, wd, "status", "--porcelain"); st != "" {
		t.Fatalf("worktree not clean after finalize: %q", st)
	}
	if exists(r.MCPConfigFile) {
		t.Fatal("MCP config (with the run token) left on disk")
	}
	if after := userState(t, f.repo); after != before {
		t.Fatalf("user checkout changed:\nbefore %s\nafter  %s", before, after)
	}
	if live, _ := layout.Probe(r.Dir); live != layout.Dead {
		t.Fatalf("lease not released: %v", live)
	}
	// Idempotent.
	if again, err := r.Finalize(bg, FinalizeOptions{}); err != nil || again != out {
		t.Fatalf("second finalize: %+v %v", again, err)
	}
}

func TestAgentCommitsInjectedFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		subpath string
		auto    bool
	}{
		{"auto-commit", "", true},
		{"leftovers", "", false},
		{"subpath", "sub", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			before := userState(t, f.repo)
			m := f.manager(t)
			var opts []opt
			prefix := ""
			if tc.subpath != "" {
				opts = append(opts, withSubpath(tc.subpath))
				prefix = tc.subpath + "/"
			}
			r := mustPrepare(t, m, assignment(opts...))
			// The agent stages everything, our files included, and commits.
			write(t, filepath.Join(r.Workdir, "feature.txt"), "feature\n")
			git(t, r.Workdir, "add", "-A")
			git(t, r.Workdir, "commit", "-q", "-m", "agent work")
			committed := strings.Join(treeFiles(t, r.Workdir, "HEAD"), "\n")
			if !strings.Contains(committed, prefix+"CLAUDE.md") || !strings.Contains(committed, prefix+".claude/skills/my-skill/SKILL.md") {
				t.Fatalf("precondition: the agent's commit should include the injected files:\n%s", committed)
			}
			write(t, filepath.Join(r.Workdir, "uncommitted.txt"), "later\n")

			out, err := r.Finalize(context.Background(), FinalizeOptions{AutoCommit: tc.auto})
			if err != nil {
				t.Fatal(err)
			}
			if out.Cleanup == "" || out.Head != out.Cleanup {
				t.Fatalf("no cleanup commit: %+v", out)
			}
			br := "refs/heads/" + out.Branch
			assertClean(t, f.repo, br, prefix)
			files := strings.Join(treeFiles(t, f.repo, br), "\n")
			if !strings.Contains(files, prefix+"feature.txt") {
				t.Fatalf("the agent's work is missing from the branch:\n%s", files)
			}
			if tc.auto != strings.Contains(files, prefix+"uncommitted.txt") {
				t.Fatalf("uncommitted.txt on branch = %v, want %v", !tc.auto, tc.auto)
			}
			if !tc.auto {
				if out.LeftoversRef == "" || git(t, f.repo, "show", out.LeftoversRef+":"+prefix+"uncommitted.txt") != "later" {
					t.Fatalf("leftovers not saved: %+v", out)
				}
			}
			if diff := git(t, f.repo, "diff", "--name-only", out.Baseline, br); strings.Contains(diff, "CLAUDE.md") || strings.Contains(diff, ".claude") {
				t.Fatalf("baseline..branch still carries injected files:\n%s", diff)
			}
			if tc.auto {
				if st := git(t, r.Workdir, "status", "--porcelain"); st != "" {
					t.Fatalf("worktree not clean after cleanup: %q", st)
				}
			}
			if after := userState(t, f.repo); after != before {
				t.Fatalf("user checkout changed:\nbefore %s\nafter  %s", before, after)
			}
		})
	}
}

func TestTrackedBriefFileRestoredLesson17(t *testing.T) {
	t.Parallel()
	const userClaude = "# Team rules\r\n\r\nNo trailing newline" // CRLF, no final newline
	for _, bypass := range []bool{false, true} {
		t.Run(fmt.Sprintf("bypass=%v", bypass), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			write(t, filepath.Join(f.repo, "CLAUDE.md"), userClaude)
			git(t, f.repo, "add", "CLAUDE.md")
			git(t, f.repo, "commit", "-q", "-m", "rules")
			before := userState(t, f.repo)
			m := f.manager(t)
			r := mustPrepare(t, m, assignment())

			got := read(t, filepath.Join(r.Workdir, "CLAUDE.md"))
			if !strings.HasPrefix(got, userClaude) || !strings.Contains(got, inject.BeginMarker) {
				t.Fatalf("brief block not appended: %q", got)
			}
			// skip-worktree hides our change from the agent's "git add -A"
			// (lesson 17: info/exclude is the user's, never touched).
			if exc := filepath.Join(f.repo, ".git", "info", "exclude"); exists(exc) && strings.Contains(read(t, exc), "CLAUDE") {
				t.Fatal("info/exclude touched")
			}
			write(t, filepath.Join(r.Workdir, "a.txt"), "a2\n")
			if bypass {
				// A determined agent clears the bit and commits our block.
				git(t, r.Workdir, "update-index", "--no-skip-worktree", "CLAUDE.md")
			}
			git(t, r.Workdir, "add", "-A")
			git(t, r.Workdir, "commit", "-q", "-m", "agent work")
			orig := git(t, f.repo, "rev-parse", "main:CLAUDE.md")
			if !bypass && git(t, r.Workdir, "rev-parse", "HEAD:CLAUDE.md") != orig {
				t.Fatal("skip-worktree did not keep the brief block out of the agent's commit")
			}
			if bypass && git(t, r.Workdir, "rev-parse", "HEAD:CLAUDE.md") == orig {
				t.Fatal("precondition: the bypassing agent should have committed the brief block")
			}

			out, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true})
			if err != nil {
				t.Fatal(err)
			}
			if out.Cleanup == "" { // the agent's "add -A" also took the skills
				t.Fatalf("no cleanup commit: %+v", out)
			}
			if got := read(t, filepath.Join(r.Workdir, "CLAUDE.md")); got != userClaude {
				t.Fatalf("CLAUDE.md not restored byte-exact: %q", got)
			}
			br := "refs/heads/" + out.Branch
			// Compared by object id: byte-exact (git output loses CRs).
			if got := git(t, f.repo, "rev-parse", br+":CLAUDE.md"); got != orig {
				t.Fatalf("branch CLAUDE.md is %s, want the user's %s", got, orig)
			}
			if git(t, f.repo, "show", br+":a.txt") != "a2" {
				t.Fatal("agent's work missing")
			}
			if st := git(t, r.Workdir, "status", "--porcelain"); st != "" {
				t.Fatalf("worktree not clean: %q", st)
			}
			if flags := git(t, r.Workdir, "ls-files", "-v", "CLAUDE.md"); !strings.HasPrefix(flags, "H ") {
				t.Fatalf("skip-worktree not cleared: %q", flags)
			}
			if after := userState(t, f.repo); after != before {
				t.Fatalf("user checkout changed:\nbefore %s\nafter  %s", before, after)
			}
		})
	}
}

func TestContinueReusesFolderAndBranch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.manager(t)
	r1 := mustPrepare(t, m, assignment())
	write(t, filepath.Join(r1.Workdir, "one.txt"), "1\n")
	out1, err := r1.Finalize(bg, FinalizeOptions{AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}

	// A follow-up (or a retry inheriting the branch) by the same agent.
	r2 := mustPrepare(t, m, assignment(withRun("01936f4e-0000-7000-8000-000000000002"), withContinue))
	if r2.Dir != r1.Dir || !r2.Adopted || !r2.Reused || r2.StartHead != out1.Head || r2.Baseline != out1.Baseline {
		t.Fatalf("continue: dir %s (was %s) adopted=%v reused=%v start=%s (want %s)",
			r2.Dir.Path, r1.Dir.Path, r2.Adopted, r2.Reused, r2.StartHead, out1.Head)
	}
	if read(t, filepath.Join(r2.Workdir, "one.txt")) != "1\n" {
		t.Fatal("previous work not in the worktree")
	}
	write(t, filepath.Join(r2.Workdir, "two.txt"), "2\n")
	out2, err := r2.Finalize(bg, FinalizeOptions{AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	if diff := git(t, f.repo, "diff", "--name-only", out2.Baseline, "refs/heads/"+out2.Branch); diff != "one.txt\ntwo.txt" {
		t.Fatalf("branch work = %q", diff)
	}
	assertClean(t, f.repo, "refs/heads/"+out2.Branch, "")

	// Another agent may not adopt the branch, whatever its name.
	_, err = m.Prepare(bg, input(assignment(withRun("01936f4e-0000-7000-8000-000000000003"), withContinue, withAgent("agent-2"))))
	if !IsWorkspaceError(err) || !errors.Is(err, worktree.ErrOwnerMismatch) {
		t.Fatalf("different owner: %v", err)
	}
	// The failure released the folder and left the worktree usable.
	if live, _ := layout.Probe(r1.Dir); live != layout.Dead {
		t.Fatalf("lease held after failed prepare: %v", live)
	}
	r4 := mustPrepare(t, m, assignment(withRun("01936f4e-0000-7000-8000-000000000004"), withContinue))
	if !r4.Reused {
		t.Fatal("worktree not reused after the failed attempt")
	}
	if _, err := r4.Finalize(bg, FinalizeOptions{AutoCommit: true}); err != nil {
		t.Fatal(err)
	}
}

func TestNewBranchOnSameSubjectRecyclesWorktree(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.manager(t)
	r1 := mustPrepare(t, m, assignment())
	write(t, filepath.Join(r1.Workdir, "one.txt"), "1\n")
	out1, err := r1.Finalize(bg, FinalizeOptions{}) // leftovers, file stays in the worktree
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(r1.Workdir, "after.txt"), "written after finalize\n")
	a := assignment(withRun("01936f4e-0000-7000-8000-000000000002"))
	a.Workspace.Branch.Name = "agent/claude/ACME-42-b"
	r2 := mustPrepare(t, m, a)
	if r2.Dir != r1.Dir || r2.Reused || exists(filepath.Join(r2.Workdir, "one.txt")) {
		t.Fatal("previous worktree not recycled")
	}
	if git(t, f.repo, "show", out1.LeftoversRef+":one.txt") != "1" {
		t.Fatal("previous leftovers lost")
	}
	last := leftoversRef(t, f.repo, out1.Branch, r1.runID, "recycled")
	if git(t, f.repo, "show", last+":after.txt") != "written after finalize" {
		t.Fatal("files written after finalize were not saved before recycling")
	}
	if _, err := r2.Finalize(bg, FinalizeOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestUnmappedRepoIsWorkspaceError(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.manager(t)
	a := assignment()
	a.Workspace.PrimaryRepo = "other"
	_, err := m.Prepare(bg, input(a))
	if !IsWorkspaceError(err) || !errors.Is(err, ErrRepoNotMapped) || !strings.Contains(err.Error(), `"other"`) {
		t.Fatalf("err = %v", err)
	}
	if es, _ := m.Layout().Entries(); len(es) != 0 {
		t.Fatalf("run folder created for an unmapped repo: %v", es)
	}

	a = assignment()
	a.Workspace.Mode = arp.ModeManagedClone
	if _, err := m.Prepare(bg, input(a)); !IsWorkspaceError(err) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("managed_clone: %v", err)
	}
	if IsWorkspaceError(wrap("x", context.Canceled)) || IsWorkspaceError(nil) {
		t.Fatal("cancellation is not a workspace error")
	}
}

func TestPrepareFailureUnwinds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	before := userState(t, f.repo)
	m := f.manager(t)
	a := assignment()
	// A second skill the server does not serve: fails after the worktree,
	// the brief and the first skill are in place.
	a.Skills = append(a.Skills, arp.Skill{Name: "missing", SHA256: strings.Repeat("ab", 32)})
	_, err := m.Prepare(bg, input(a))
	if !IsWorkspaceError(err) {
		t.Fatalf("err = %v", err)
	}
	es, _ := m.Layout().Entries()
	if len(es) != 1 {
		t.Fatalf("entries %v", es)
	}
	dir := es[0].Dir
	if live, _ := layout.Probe(dir); live != layout.Dead {
		t.Fatalf("lease not released: %v", live)
	}
	if wts := git(t, f.repo, "worktree", "list", "--porcelain"); strings.Count(wts, "worktree ") != 1 {
		t.Fatalf("fresh worktree not removed:\n%s", wts)
	}
	if des, _ := os.ReadDir(dir.Workdir()); len(des) != 0 {
		t.Fatalf("workdir not empty: %v", des)
	}
	if matches, _ := filepath.Glob(filepath.Join(dir.StateDir(), "mcp-*")); len(matches) != 0 {
		t.Fatalf("MCP files left: %v", matches)
	}
	if after := userState(t, f.repo); after != before {
		t.Fatalf("user checkout changed:\nbefore %s\nafter  %s", before, after)
	}
	// The next attempt starts clean on the same branch name.
	r := mustPrepare(t, m, assignment(withRun("01936f4e-0000-7000-8000-000000000002")))
	if _, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true}); err != nil {
		t.Fatal(err)
	}
}

func TestMCPConfigAndRunToken(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.manager(t)
	r := mustPrepare(t, m, assignment())
	defer func() { _, _ = r.Finalize(bg, FinalizeOptions{}) }()

	fi, err := os.Stat(r.MCPConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("MCP config mode %v", fi.Mode().Perm())
	}
	if filepath.Dir(r.MCPConfigFile) != r.Dir.StateDir() || strings.HasPrefix(r.MCPConfigFile, r.Workdir) {
		t.Fatalf("MCP config at %s, want in the state dir", r.MCPConfigFile)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(read(t, r.MCPConfigFile)), &cfg); err != nil {
		t.Fatal(err)
	}
	srv := cfg.MCPServers["app"]
	if srv.Headers["Authorization"] != "Bearer "+runToken || strings.Contains(srv.URL, runToken) || srv.Type != "http" {
		t.Fatalf("MCP config %+v", cfg)
	}
	if strings.Count(read(t, r.MCPConfigFile), runToken) != 1 {
		t.Fatal("token outside the header")
	}
	if r.Env[RunTokenEnv] != runToken {
		t.Fatalf("env %v", r.Env)
	}

	spec := drivers.RunSpec{Prompt: "do the thing", Env: map[string]string{RunTokenEnv: "spoofed", "OTHER": "x"}}
	r.Apply(&spec)
	if spec.Workdir != r.Workdir || spec.MCPConfigFile != r.MCPConfigFile || spec.Env[RunTokenEnv] != runToken || spec.Env["OTHER"] != "x" {
		t.Fatalf("spec %+v", spec)
	}
	for name, v := range map[string]string{
		"workdir": spec.Workdir, "mcp file": spec.MCPConfigFile, "mcp inline": string(spec.MCPConfig),
		"args": strings.Join(spec.ExtraArgs, " "), "prompt": spec.Prompt,
	} {
		if strings.Contains(v, runToken) {
			t.Fatalf("run token in %s (argv-like field)", name)
		}
	}
	// Nothing in the workdir carries the token either.
	_ = filepath.WalkDir(r.Workdir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.Contains(read(t, p), runToken) {
			t.Errorf("run token in %s", p)
		}
		if d != nil && d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		return nil
	})

	// A provider with a private home gets it in the environment.
	if m.cfg.ProviderHomeEnv["codex"] != "CODEX_HOME" {
		t.Fatal("default provider homes")
	}
}

func TestCodexHomeAndUnsupportedMCP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.manager(t)
	a := assignment()
	a.Agent.Provider = "codex"
	in := input(a)
	in.BriefFile, in.SkillsDir = "AGENTS.md", ".agents/skills"
	// No MCP format for codex yet: a clear workspace error, unwound.
	if _, err := m.Prepare(bg, in); !IsWorkspaceError(err) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
	a.MCPServers = nil
	r, err := m.Prepare(bg, in)
	if err != nil {
		t.Fatal(err)
	}
	home := r.Env["CODEX_HOME"]
	if home != r.Dir.ProviderHome("codex") || !exists(home) || r.MCPConfigFile != "" {
		t.Fatalf("env %v mcp %q", r.Env, r.MCPConfigFile)
	}
	if !exists(filepath.Join(r.Workdir, "AGENTS.md")) || exists(filepath.Join(r.Workdir, "CLAUDE.md")) {
		t.Fatal("brief file of the provider not used")
	}
	if _, err := r.Finalize(bg, FinalizeOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestFinalizeWithCancelledContext(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.manager(t)
	r := mustPrepare(t, m, assignment())
	write(t, filepath.Join(r.Workdir, "x.txt"), "x\n")
	ctx, cancel := context.WithCancel(bg)
	cancel()
	out, err := r.Finalize(ctx, FinalizeOptions{AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	if out.AutoCommit == "" || exists(filepath.Join(r.Workdir, "CLAUDE.md")) {
		t.Fatalf("outcome %+v", out)
	}
	if flags := git(t, r.Workdir, "ls-files", "-v"); strings.Contains(flags, "S ") {
		t.Fatalf("skip-worktree left:\n%s", flags)
	}
}

// ---- crash recovery ----

// crashHelper runs in a child process: it prepares a run, simulates the
// agent's work and exits without finalizing (as a crash would).
func crashHelper() int {
	f := &fixture{root: os.Getenv("AGENTD_WS_ROOT"), repo: os.Getenv("AGENTD_WS_REPO"), runs: os.Getenv("AGENTD_WS_RUNS"), now: time.Now()}
	m, err := New(f.config())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	r, err := m.Prepare(bg, input(assignment()))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	_ = os.WriteFile(filepath.Join(r.Workdir, "b.txt"), []byte("b-crash\n"), 0o644)
	_ = os.WriteFile(filepath.Join(r.Workdir, "crash-new.txt"), []byte("unsaved\n"), 0o644)
	fmt.Println(r.Workdir)
	os.Exit(0) // no Finalize: the lease fd is closed by the kernel
	return 0
}

func TestCrashRecoveryAtStartup(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, filepath.Join(f.repo, "CLAUDE.md"), "user rules\n")
	git(t, f.repo, "add", "CLAUDE.md")
	git(t, f.repo, "commit", "-q", "-m", "rules")
	before := userState(t, f.repo)

	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), crashEnv+"=1", "AGENTD_WS_ROOT="+f.root, "AGENTD_WS_REPO="+f.repo, "AGENTD_WS_RUNS="+f.runs)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	outb, err := cmd.Output()
	if err != nil {
		t.Fatalf("helper: %v\n%s", err, stderr.String())
	}
	wd := strings.TrimSpace(string(outb))
	if !strings.Contains(read(t, filepath.Join(wd, "CLAUDE.md")), inject.BeginMarker) {
		t.Fatal("precondition: brief injected by the crashed daemon")
	}
	dir := layout.RunDir{Path: filepath.Dir(wd)}
	if live, _ := layout.Probe(dir); live != layout.Dead {
		t.Fatalf("owner should be dead: %v", live)
	}
	if o, _ := layout.ReadOwner(dir); o == nil || o.ReleasedAt != nil {
		t.Fatalf("owner %+v", o)
	}

	if des, _ := os.ReadDir(filepath.Join(f.root, "tmp")); len(des) != 1 {
		t.Fatalf("precondition: the crashed run's TMPDIR exists: %v", des)
	}
	m := f.manager(t)
	if err := m.Startup(bg); err != nil {
		t.Fatal(err)
	}
	if des, _ := os.ReadDir(filepath.Join(f.root, "tmp")); len(des) != 0 {
		t.Fatalf("the crashed run's TMPDIR survived Startup: %v", des)
	}
	if got := read(t, filepath.Join(wd, "CLAUDE.md")); got != "user rules\n" {
		t.Fatalf("CLAUDE.md not restored: %q", got)
	}
	if exists(filepath.Join(wd, ".claude")) {
		t.Fatal("skills left in the workdir")
	}
	if flags := git(t, wd, "ls-files", "-v", "CLAUDE.md"); !strings.HasPrefix(flags, "H ") {
		t.Fatalf("skip-worktree not cleared: %q", flags)
	}
	if matches, _ := filepath.Glob(filepath.Join(dir.StateDir(), "mcp-*")); len(matches) != 0 {
		t.Fatalf("MCP config with the token left: %v", matches)
	}
	ref := leftoversRef(t, f.repo, "agent/claude/ACME-42", assignment().Run.ID, "recovered")
	if got := git(t, f.repo, "show", ref+":crash-new.txt"); got != "unsaved" {
		t.Fatalf("unsaved work not in leftovers: %q", got)
	}
	if got := git(t, f.repo, "show", ref+":b.txt"); got != "b-crash" {
		t.Fatalf("b.txt in leftovers = %q", got)
	}
	assertClean(t, f.repo, ref, "")
	if got := git(t, f.repo, "show", ref+":CLAUDE.md"); got != "user rules" {
		t.Fatalf("leftovers CLAUDE.md = %q", got)
	}
	// Work is preserved in the worktree too; nothing was committed on the branch.
	if read(t, filepath.Join(wd, "crash-new.txt")) != "unsaved\n" {
		t.Fatal("worktree files deleted")
	}
	if live, _ := layout.Probe(dir); live != layout.Dead {
		t.Fatalf("lock held after recovery: %v", live)
	}
	if rec, _ := readRecord(dir); rec == nil || !rec.Finalized {
		t.Fatalf("record %+v", rec)
	}
	if after := userState(t, f.repo); after != before {
		t.Fatalf("user checkout changed:\nbefore %s\nafter  %s", before, after)
	}
	// A second startup is a no-op; a follow-up run can continue the branch.
	if err := m.Startup(bg); err != nil {
		t.Fatal(err)
	}
	r := mustPrepare(t, m, assignment(withRun("01936f4e-0000-7000-8000-000000000002"), withContinue))
	if _, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true}); err != nil {
		t.Fatal(err)
	}
}

// ---- GC ----

type oracle struct{ st gc.Status }

func (o oracle) SubjectStatus(context.Context, layout.Scope, layout.Subject) (gc.Status, error) {
	return o.st, nil
}

func TestGCRemovesFinishedRunNotCheckout(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.manager(t)
	r := mustPrepare(t, m, assignment())
	write(t, filepath.Join(r.Workdir, "done.txt"), "done\n")
	out, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	// Something the agent left after finalize (e.g. a build output).
	write(t, filepath.Join(r.Workdir, "late.txt"), "late\n")
	before := userState(t, f.repo)

	// Repository no longer mapped: GC refuses to touch it.
	cfg := f.config()
	cfg.Repos = map[string]string{}
	unmapped, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := unmapped.GC(oracle{gc.Status{Kind: gc.Finished, FinishedAt: f.now}})
	c.Now = func() time.Time { return f.now.Add(25 * time.Hour) }
	res, err := c.RunOnce(bg)
	if err != nil || len(res) != 1 || res[0].Removed || res[0].Err == nil {
		t.Fatalf("unmapped GC: %+v %v", res, err)
	}
	if !exists(r.Workdir) {
		t.Fatal("worktree removed without a mapping")
	}

	c = m.GC(oracle{gc.Status{Kind: gc.Finished, FinishedAt: f.now}})
	if len(c.Protected) != 1 || c.Protected[0] != f.repo {
		t.Fatalf("protected %v", c.Protected)
	}
	// Not yet: finished less than 24h ago.
	res, err = c.RunOnce(bg)
	if err != nil || len(res) != 1 || res[0].Removed {
		t.Fatalf("early GC: %+v %v", res, err)
	}
	c.Now = func() time.Time { return f.now.Add(25 * time.Hour) }
	res, err = c.RunOnce(bg)
	if err != nil || len(res) != 1 || !res[0].Removed || res[0].Err != nil {
		t.Fatalf("GC: %+v %v", res, err)
	}
	if exists(r.Dir.Path) {
		t.Fatal("run folder still there")
	}
	if wts := git(t, f.repo, "worktree", "list", "--porcelain"); strings.Count(wts, "worktree ") != 1 || !strings.Contains(wts, "worktree "+f.repo) {
		t.Fatalf("worktrees after GC:\n%s", wts)
	}
	if git(t, f.repo, "show", "refs/heads/"+out.Branch+":done.txt") != "done" {
		t.Fatal("branch lost")
	}
	ref := leftoversRef(t, f.repo, out.Branch, assignment().Run.ID, "gc")
	if git(t, f.repo, "show", ref+":late.txt") != "late" {
		t.Fatal("files left in the worktree were not saved before removal")
	}
	if after := userState(t, f.repo); after != before {
		t.Fatalf("user checkout changed:\nbefore %s\nafter  %s", before, after)
	}
	if !exists(filepath.Join(f.repo, "a.txt")) {
		t.Fatal("user checkout touched")
	}
}

func TestGCWithSubdirectoryMapping(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := f.config()
	cfg.Repos = map[string]string{"app": filepath.Join(f.repo, "sub")} // monorepo-style link
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := mustPrepare(t, m, assignment())
	if _, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true}); err != nil {
		t.Fatal(err)
	}
	c := m.GC(oracle{gc.Status{Kind: gc.Finished, FinishedAt: f.now}})
	c.Now = func() time.Time { return f.now.Add(25 * time.Hour) }
	res, err := c.RunOnce(bg)
	if err != nil || len(res) != 1 || !res[0].Removed {
		t.Fatalf("GC: %+v %v", res, err)
	}
	if !exists(filepath.Join(f.repo, "sub", "s.txt")) {
		t.Fatal("user checkout touched")
	}
}

func TestAgentStagesInjectedFilesWithoutCommitting(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.manager(t)
	r := mustPrepare(t, m, assignment())
	write(t, filepath.Join(r.Workdir, "staged.txt"), "s\n")
	git(t, r.Workdir, "add", "-A") // our files are now in the worktree index
	out, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	br := "refs/heads/" + out.Branch
	assertClean(t, f.repo, br, "")
	if git(t, f.repo, "show", br+":staged.txt") != "s" {
		t.Fatal("staged work missing")
	}
	if st := git(t, r.Workdir, "status", "--porcelain"); st != "" {
		t.Fatalf("worktree not clean: %q", st)
	}
}

// A branch reset below the snapshot of the developer's state is not
// deliverable: the flag survives the cleanup commit of injected files.
func TestBaselineLostIsNotDeliverable(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, filepath.Join(f.repo, "a.txt"), "a-dirty\n")
	m := f.manager(t)
	r := mustPrepare(t, m, assignment())
	git(t, r.Workdir, "reset", "-q", "--hard", "HEAD~1")
	write(t, filepath.Join(r.Workdir, "feature.txt"), "feature\n")
	git(t, r.Workdir, "add", "-A") // injected files included: scrub runs
	git(t, r.Workdir, "commit", "-q", "-m", "agent work")
	out, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	if out.Cleanup == "" || out.Head != out.Cleanup || !out.HasWork || !out.BaselineLost || out.Deliverable() || out.BaselineLostRef == "" {
		t.Fatalf("outcome %+v", out)
	}
	err = out.BaselineErr()
	if !errors.Is(err, ErrBaselineLost) || FailureReason(err) != arp.FailWorkspaceError {
		t.Fatalf("BaselineErr = %v", err)
	}
	if git(t, f.repo, "rev-parse", out.BaselineLostRef) == "" {
		t.Fatal("head not pinned")
	}

	// The normal case is deliverable.
	f2 := newFixture(t)
	write(t, filepath.Join(f2.repo, "a.txt"), "a-dirty\n")
	r2 := mustPrepare(t, f2.manager(t), assignment())
	write(t, filepath.Join(r2.Workdir, "feature.txt"), "feature\n")
	out2, err := r2.Finalize(bg, FinalizeOptions{AutoCommit: true})
	if err != nil || !out2.Deliverable() || out2.BaselineLost || out2.BaselineErr() != nil {
		t.Fatalf("%+v %v", out2, err)
	}
}

// A worktree deleted by hand stays registered in git; continuing the branch
// must recreate it instead of failing with "checked out" forever.
func TestContinueAfterWorktreeDeletedByHand(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.manager(t)
	r1 := mustPrepare(t, m, assignment())
	write(t, filepath.Join(r1.Workdir, "one.txt"), "1\n")
	if _, err := r1.Finalize(bg, FinalizeOptions{AutoCommit: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(r1.Workdir); err != nil {
		t.Fatal(err)
	}
	r2 := mustPrepare(t, m, assignment(withRun("01936f4e-0000-7000-8000-000000000002"), withContinue))
	if r2.Reused || !r2.Adopted || read(t, filepath.Join(r2.Workdir, "one.txt")) != "1\n" {
		t.Fatalf("reused=%v adopted=%v", r2.Reused, r2.Adopted)
	}
	if _, err := r2.Finalize(bg, FinalizeOptions{AutoCommit: true}); err != nil {
		t.Fatal(err)
	}
}
