package layout

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	scopeID = "01936f4e-8a1b-7c3d-9e2f-0a1b2c3d4e5f"
	subID   = "01936f4e-8a1b-7aaa-bbbb-cccc11223344"
	subID2  = "01936f4e-8a1b-7aaa-bbbb-cccc55667788" // same timestamp head
	agentID = "01936f4e-8a1b-7ccc-dddd-eeee99aabbcc"
	agent2  = "01936f4e-8a1b-7ccc-dddd-eeeeddeeff00"
)

func newLayout(t *testing.T) *Layout {
	t.Helper()
	l, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestResolveUsesUUIDTail(t *testing.T) {
	l := newLayout(t)
	sc := Scope{Name: "Acme Web", ID: scopeID}
	a, err := l.Resolve(sc, Subject{Type: "story", ID: subID, Key: "ACME-42"}, agentID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := l.Resolve(sc, Subject{Type: "story", ID: subID2, Key: "ACME-43"}, agentID)
	if err != nil {
		t.Fatal(err)
	}
	if a.Rel != "Acme-Web-2c3d4e5f/ACME-42-11223344-99aabbcc" || b.Rel != "Acme-Web-2c3d4e5f/ACME-43-55667788-99aabbcc" {
		t.Fatalf("rels %q %q", a.Rel, b.Rel)
	}
	for _, p := range []string{a.Dir.Workdir(), a.Dir.Logs(), a.Dir.StateDir()} {
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
			t.Fatalf("%s: %v", p, err)
		}
	}
	if fi, _ := os.Stat(a.Dir.StateDir()); fi.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode %v", fi.Mode())
	}
	if got := a.Dir.ProviderHome("codex"); got != filepath.Join(a.Dir.Path, "home", "codex") {
		t.Fatal(got)
	}
}

func TestPathIsFrozenAcrossRenames(t *testing.T) {
	l := newLayout(t)
	sc := Scope{Name: "acme", ID: scopeID}
	first, err := l.Resolve(sc, Subject{Type: "story", ID: subID, Key: "ACME-42"}, agentID)
	if err != nil {
		t.Fatal(err)
	}
	// The issue moves to another project key and the workspace is renamed.
	again, err := l.Resolve(Scope{Name: "renamed", ID: scopeID}, Subject{Type: "story", ID: subID, Key: "NEW-7"}, agentID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Dir.Path != first.Dir.Path {
		t.Fatalf("path moved: %s → %s", first.Dir.Path, again.Dir.Path)
	}
	// Survives a restart of the daemon (a fresh Layout on the same root).
	l2, err := New(l.Root())
	if err != nil {
		t.Fatal(err)
	}
	e, ok, err := l2.Lookup(sc, Subject{Type: "story", ID: subID}, agentID)
	if err != nil || !ok || e.Dir.Path != first.Dir.Path {
		t.Fatalf("lookup %v %v %+v", ok, err, e)
	}
}

// Two agents on the same subject never share a folder, and each keeps its
// frozen path across a rename of the subject.
func TestOneFolderPerAgent(t *testing.T) {
	l := newLayout(t)
	sc := Scope{Name: "acme", ID: scopeID}
	sub := Subject{Type: "story", ID: subID, Key: "ACME-42"}
	a, err := l.Resolve(sc, sub, agentID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := l.Resolve(sc, sub, agent2)
	if err != nil {
		t.Fatal(err)
	}
	if a.Dir.Path == b.Dir.Path || a.Rel != "acme-2c3d4e5f/ACME-42-11223344-99aabbcc" || b.Rel != "acme-2c3d4e5f/ACME-42-11223344-ddeeff00" {
		t.Fatalf("rels %q %q", a.Rel, b.Rel)
	}
	if a.AgentID != agentID || b.AgentID != agent2 {
		t.Fatalf("agents %q %q", a.AgentID, b.AgentID)
	}
	renamed := Subject{Type: "story", ID: subID, Key: "NEW-7"}
	for _, want := range []Entry{a, b} {
		got, err := l.Resolve(sc, renamed, want.AgentID)
		if err != nil || got.Dir.Path != want.Dir.Path {
			t.Fatalf("agent %s: path moved %s → %s (%v)", want.AgentID, want.Dir.Path, got.Dir.Path, err)
		}
	}
	if _, err := l.Resolve(sc, sub, ""); err == nil {
		t.Fatal("empty agent id accepted")
	}
	if ents, _ := l.Entries(); len(ents) != 2 {
		t.Fatalf("entries: %d", len(ents))
	}
}

func TestResolveConcurrentSameSubject(t *testing.T) {
	l := newLayout(t)
	var wg sync.WaitGroup
	paths := make([]string, 8)
	for i := range paths {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e, err := l.Resolve(Scope{Name: "w", ID: scopeID}, Subject{Type: "story", ID: subID, Key: "K-1"}, agentID)
			if err != nil {
				t.Error(err)
			}
			paths[i] = e.Dir.Path
		}()
	}
	wg.Wait()
	for _, p := range paths {
		if p != paths[0] {
			t.Fatalf("different paths: %v", paths)
		}
	}
}

func TestTailCollisionGetsSuffix(t *testing.T) {
	l := newLayout(t)
	sc := Scope{Name: "w", ID: scopeID}
	a, _ := l.Resolve(sc, Subject{Type: "story", ID: "aaaa-11223344", Key: "K-1"}, agentID)
	b, err := l.Resolve(sc, Subject{Type: "story", ID: "bbbb-11223344", Key: "K-1"}, agentID)
	if err != nil {
		t.Fatal(err)
	}
	if a.Dir.Path == b.Dir.Path || !strings.HasSuffix(b.Rel, "-2") {
		t.Fatalf("%q %q", a.Rel, b.Rel)
	}
}

func TestSanitizeAndTail(t *testing.T) {
	for in, want := range map[string]string{
		"ACME-42":                "ACME-42",
		"../../etc/passwd":       "etc-passwd",
		"..":                     "x",
		"":                       "x",
		"a b/c\\d:e":             "a-b-c-d-e",
		".hidden":                "hidden",
		"città è bella":          "citt-bella",
		strings.Repeat("a", 100): strings.Repeat("a", 48),
	} {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Tail("0193ABCD-0000-7000-8000-00000000BEEF"); got != "0000beef" {
		t.Errorf("tail %q", got)
	}
	if got := Tail("not/a/uuid"); len(got) != TailLen || strings.ContainsAny(got, "/.") {
		t.Errorf("tail of non-uuid %q", got)
	}
}

// Lesson 19: on macOS t.TempDir() lives under /var, a symlink to /private/var.
// The layout canonicalizes its root so paths compare byte by byte.
func TestRootIsCanonical(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	l, err := New(link)
	if err != nil {
		t.Fatal(err)
	}
	canon, _ := filepath.EvalSymlinks(dir)
	if l.Root() != canon {
		t.Fatalf("root %q, want %q", l.Root(), canon)
	}
	e, err := l.Resolve(Scope{Name: "w", ID: scopeID}, Subject{Type: "story", ID: subID}, agentID)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.CheckRunDir(e.Dir.Path); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{l.Root(), filepath.Dir(e.Dir.Path), e.Dir.Workdir(), filepath.Join(link, e.Rel), "/"} {
		if err := l.CheckRunDir(bad); err == nil {
			t.Errorf("CheckRunDir(%q) accepted", bad)
		}
	}
}

func TestOwnerLiveness(t *testing.T) {
	l := newLayout(t)
	e, _ := l.Resolve(Scope{Name: "w", ID: scopeID}, Subject{Type: "story", ID: subID}, agentID)
	if v, err := Probe(e.Dir); err != nil || v != NoLock {
		t.Fatalf("fresh folder: %v %v", v, err)
	}
	if _, err := os.Stat(e.Dir.LockFile()); !os.IsNotExist(err) {
		t.Fatal("probe must not create the lock file")
	}

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	lease, err := l.Acquire(e.Dir, Owner{DaemonID: "d1", RunID: "r1"})
	if err != nil {
		t.Fatal(err)
	}
	// flock belongs to the open file description: a second descriptor, even
	// in this process, sees the owner as alive, exactly like another process.
	if v, _ := Probe(e.Dir); v != Alive {
		t.Fatalf("held lock probed as %v", v)
	}
	if _, err := l.Acquire(e.Dir, Owner{DaemonID: "d2"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second acquire: %v", err)
	}
	if _, err := TryLock(e.Dir); !errors.Is(err, ErrBusy) {
		t.Fatalf("trylock: %v", err)
	}
	o, err := ReadOwner(e.Dir)
	if err != nil || o.DaemonID != "d1" || o.RunID != "r1" || o.PID != os.Getpid() || !o.AcquiredAt.Equal(now) {
		t.Fatalf("owner %+v %v", o, err)
	}

	now = now.Add(time.Hour)
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if v, _ := Probe(e.Dir); v != Dead {
		t.Fatalf("released lock probed as %v", v)
	}
	o, _ = ReadOwner(e.Dir)
	if !o.LastUsed().Equal(now) {
		t.Fatalf("last used %v", o.LastUsed())
	}
	lk, err := TryLock(e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	lk.Unlock()
	lk.Unlock()
}

func TestLockIsNotInheritedByChildren(t *testing.T) {
	l := newLayout(t)
	e, _ := l.Resolve(Scope{Name: "w", ID: scopeID}, Subject{Type: "story", ID: subID}, agentID)
	lk, err := TryLock(e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Unlock()
	// The descriptor carries FD_CLOEXEC, so an agent process never holds it.
	if !hasCloexec(t, lk.f) {
		t.Fatal("lock descriptor would leak into child processes")
	}
}

func TestHasContent(t *testing.T) {
	l := newLayout(t)
	e, _ := l.Resolve(Scope{Name: "w", ID: scopeID}, Subject{Type: "story", ID: subID}, agentID)
	lease, _ := l.Acquire(e.Dir, Owner{DaemonID: "d"})
	_ = lease.Release()
	_ = os.WriteFile(filepath.Join(e.Dir.StateDir(), "x"), []byte("x"), 0o600)
	if has, err := HasContent(e.Dir); err != nil || has {
		t.Fatalf("bookkeeping only: %v %v", has, err)
	}
	_ = os.WriteFile(filepath.Join(e.Dir.Workdir(), "f"), nil, 0o600)
	if has, _ := HasContent(e.Dir); !has {
		t.Fatal("content not seen")
	}
}

func TestDiscardNeedsLockAndForgets(t *testing.T) {
	l := newLayout(t)
	sc, sub := Scope{Name: "w", ID: scopeID}, Subject{Type: "story", ID: subID, Key: "K-1"}
	e, _ := l.Resolve(sc, sub, agentID)
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(outside, "keep"), []byte("user"), 0o600)
	_ = os.Symlink(outside, filepath.Join(e.Dir.Workdir(), "link"))

	if err := l.Discard(e, nil); err == nil {
		t.Fatal("discard without lock")
	}
	lk, err := TryLock(e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Discard(e, lk); err != nil {
		t.Fatal(err)
	}
	lk.Unlock()
	if _, err := os.Stat(e.Dir.Path); !os.IsNotExist(err) {
		t.Fatal("folder still there")
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatal("followed a symlink out of the run folder")
	}
	if _, ok, _ := l.Lookup(sc, sub, agentID); ok {
		t.Fatal("mapping not forgotten")
	}
	if des, _ := os.ReadDir(filepath.Join(l.Root(), trashName)); len(des) != 0 {
		t.Fatalf("trash not emptied: %v", des)
	}
}

// Lesson 20: socket paths must stay under ~104 bytes.
func TestShortTempDirFitsSockets(t *testing.T) {
	dir, err := ShortTempDir("agentd-test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	p, err := SocketPath(dir, "control.sock")
	if err != nil {
		t.Fatal(err)
	}
	if len(p) > 64 {
		t.Fatalf("base too long: %q", p)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if _, err := SocketPath(dir, strings.Repeat("s", 100)); err == nil {
		t.Fatal("over-long socket path accepted")
	}
}

func hasCloexec(t *testing.T, f *os.File) bool {
	t.Helper()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFD, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	return flags&syscall.FD_CLOEXEC != 0
}
