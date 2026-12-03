//go:build unix

package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/workspace/layout"
)

// Lesson 20: each run gets a private TMPDIR under a short base, removed at
// Finalize; another live run's directory is never touched.
func TestRunTempDir(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := f.config()
	cfg.TempRoot = "" // the real short base
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r1 := mustPrepare(t, m, assignment())
	r2 := mustPrepare(t, m, assignment(withAgent("agent-2"), withRun("01936f4e-0000-7000-8000-000000000002"),
		func(a *arp.RunAssignment) { a.Workspace.Branch.Name = "agent/other/ACME-42" }))
	t.Cleanup(func() { _ = forceRemoveAll(r1.TempDir); _ = forceRemoveAll(r2.TempDir) })

	for _, r := range []*Run{r1, r2} {
		if filepath.Dir(r.TempDir) != layout.ShortTempBase() {
			t.Fatalf("TempDir %s not under %s", r.TempDir, layout.ShortTempBase())
		}
		fi, err := os.Lstat(r.TempDir)
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("TempDir %v %v", fi, err)
		}
		for _, k := range []string{"TMPDIR", "TMP", "TEMP"} {
			if r.Env[k] != r.TempDir {
				t.Fatalf("%s = %q, want %q", k, r.Env[k], r.TempDir)
			}
		}
		// Room for a socket named by the agent's tools.
		if _, err := layout.SocketPath(r.TempDir, "tool-server-"+strings.Repeat("x", 24)+".sock"); err != nil {
			t.Fatal(err)
		}
	}
	if r1.TempDir == r2.TempDir {
		t.Fatal("two runs share a TMPDIR")
	}
	// The agent leaves files, a read-only tree and a link to the user's repo.
	write(t, filepath.Join(r1.TempDir, "ro", "f"), "x")
	if err := os.Chmod(filepath.Join(r1.TempDir, "ro"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.repo, filepath.Join(r1.TempDir, "repo")); err != nil {
		t.Fatal(err)
	}

	if _, err := r1.Finalize(bg, FinalizeOptions{AutoCommit: true}); err != nil {
		t.Fatal(err)
	}
	if exists(r1.TempDir) {
		t.Fatal("TMPDIR left after Finalize")
	}
	if !exists(filepath.Join(f.repo, "a.txt")) {
		t.Fatal("followed a link out of the TMPDIR")
	}
	if !exists(r2.TempDir) {
		t.Fatal("another live run's TMPDIR removed")
	}
	if _, err := r2.Finalize(bg, FinalizeOptions{}); err != nil {
		t.Fatal(err)
	}
	if exists(r2.TempDir) {
		t.Fatal("TMPDIR left after Finalize")
	}
}

// Cleanup picks only real directories of this user carrying the folder's
// prefix: never a link with that name, never another folder's directory.
func TestRemoveTempDirsOwnerChecks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.manager(t)
	tmp := filepath.Join(f.root, "tmp")
	a := layout.RunDir{Path: filepath.Join(f.runs, "x", "a")}
	b := layout.RunDir{Path: filepath.Join(f.runs, "x", "b")}
	da, err := m.makeTempDir(a)
	if err != nil {
		t.Fatal(err)
	}
	db, err := m.makeTempDir(b)
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(f.root, "victim")
	write(t, filepath.Join(victim, "keep"), "keep")
	if err := os.Symlink(victim, filepath.Join(tmp, tempPrefix(a)+"evil")); err != nil {
		t.Fatal(err)
	}
	if err := m.removeTempDirs(a); err != nil {
		t.Fatal(err)
	}
	if exists(da) {
		t.Fatal("own directory not removed")
	}
	if !exists(db) {
		t.Fatal("another folder's directory removed")
	}
	if !exists(filepath.Join(victim, "keep")) || !exists(filepath.Join(tmp, tempPrefix(a)+"evil")) {
		t.Fatal("followed or removed a link")
	}
}

// GC removes the TMPDIR a dead run left behind, together with its folder.
func TestGCRemovesDeadRunTempDir(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.manager(t)
	r := mustPrepare(t, m, assignment())
	if _, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true}); err != nil {
		t.Fatal(err)
	}
	// As if a crash had left one behind after a finalize.
	orphan, err := m.makeTempDir(r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Startup(bg); err != nil {
		t.Fatal(err)
	}
	if exists(orphan) {
		t.Fatal("Startup left a dead run's TMPDIR")
	}
	orphan, _ = m.makeTempDir(r.Dir)
	f.now = f.now.Add(15 * 24 * 3600e9)
	res, err := m.GC(oracle{}).RunOnce(bg)
	if err != nil || len(res) != 1 || !res[0].Removed {
		t.Fatalf("gc %+v %v", res, err)
	}
	if exists(orphan) {
		t.Fatal("GC left a dead run's TMPDIR")
	}
}
