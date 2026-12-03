package gc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/workspace/layout"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func TestDecide(t *testing.T) {
	h := time.Hour
	netErr := errors.New("connection refused")
	for _, tc := range []struct {
		name    string
		now     time.Time
		in      Input
		want    Action
		wantNFS time.Time
	}{
		{"owner alive beats everything", t0.Add(30 * 24 * h),
			Input{Liveness: layout.Alive, OwnerKnown: true, HasContent: true, LastUsed: t0, Status: Status{Kind: Finished, FinishedAt: t0}}, Keep, time.Time{}},
		{"unknown owner with content is left alone", t0.Add(30 * 24 * h),
			Input{Liveness: layout.Dead, HasContent: true, LastUsed: t0, Status: Status{Kind: Finished, FinishedAt: t0}}, Keep, time.Time{}},
		{"unowned empty folder just resolved (run about to acquire)", t0.Add(23 * h),
			Input{Liveness: layout.NoLock, CreatedAt: t0}, Keep, time.Time{}},
		{"unowned empty folder, stale", t0.Add(24 * h), Input{Liveness: layout.NoLock, CreatedAt: t0}, Clean, time.Time{}},
		{"finished 23h ago", t0.Add(23 * h),
			Input{Liveness: layout.Dead, OwnerKnown: true, HasContent: true, LastUsed: t0, Status: Status{Kind: Finished, FinishedAt: t0}}, Keep, time.Time{}},
		{"finished 24h ago", t0.Add(24 * h),
			Input{Liveness: layout.Dead, OwnerKnown: true, HasContent: true, LastUsed: t0, Status: Status{Kind: Finished, FinishedAt: t0}}, Clean, time.Time{}},
		{"finished, then a follow-up run used it", t0.Add(30 * h),
			Input{Liveness: layout.Dead, OwnerKnown: true, HasContent: true, LastUsed: t0.Add(10 * h), Status: Status{Kind: Finished, FinishedAt: t0}}, Keep, time.Time{}},
		{"active, recent", t0.Add(13 * 24 * h),
			Input{Liveness: layout.Dead, OwnerKnown: true, HasContent: true, LastUsed: t0, Status: Status{Kind: Active}}, Keep, time.Time{}},
		{"active but unused for 14 days", t0.Add(14 * 24 * h),
			Input{Liveness: layout.Dead, OwnerKnown: true, HasContent: true, LastUsed: t0, Status: Status{Kind: Active}}, Clean, time.Time{}},
		{"hard limit even when the server is unreachable", t0.Add(15 * 24 * h),
			Input{Liveness: layout.Dead, OwnerKnown: true, HasContent: true, LastUsed: t0, StatusErr: netErr}, Clean, time.Time{}},
		{"network error is not a 404", t0.Add(5 * 24 * h),
			Input{Liveness: layout.Dead, OwnerKnown: true, HasContent: true, LastUsed: t0, StatusErr: netErr, NotFoundSince: t0.Add(h)}, Keep, t0.Add(h)},
		{"first 404 starts the 72h clock", t0.Add(h),
			Input{Liveness: layout.Dead, OwnerKnown: true, HasContent: true, LastUsed: t0, Status: Status{Kind: NotFound}}, Keep, t0.Add(h)},
		{"404 for 71h", t0.Add(72 * h),
			Input{Liveness: layout.Dead, OwnerKnown: true, HasContent: true, LastUsed: t0, Status: Status{Kind: NotFound}, NotFoundSince: t0.Add(h)}, Keep, t0.Add(h)},
		{"404 for 72h", t0.Add(73 * h),
			Input{Liveness: layout.Dead, OwnerKnown: true, HasContent: true, LastUsed: t0, Status: Status{Kind: NotFound}, NotFoundSince: t0.Add(h)}, Clean, time.Time{}},
		{"access back: the 404 clock resets", t0.Add(50 * h),
			Input{Liveness: layout.Dead, OwnerKnown: true, HasContent: true, LastUsed: t0, Status: Status{Kind: Active}, NotFoundSince: t0.Add(h)}, Keep, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Decide(tc.now, tc.in)
			if d.Action != tc.want || !d.NotFoundSince.Equal(tc.wantNFS) {
				t.Fatalf("got %v (%s) nfs=%v, want %v nfs=%v", d.Action, d.Reason, d.NotFoundSince, tc.want, tc.wantNFS)
			}
		})
	}
}

type fakeOracle struct {
	mu     sync.Mutex
	status map[string]Status
	err    error
	asked  int
}

func (o *fakeOracle) SubjectStatus(_ context.Context, _ layout.Scope, s layout.Subject) (Status, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.asked++
	return o.status[s.ID], o.err
}

type fakeRemover struct{ removed []string }

func (r *fakeRemover) RemoveWorktree(_ context.Context, wd string) error {
	r.removed = append(r.removed, wd)
	return nil
}

type env struct {
	l      *layout.Layout
	o      *fakeOracle
	r      *fakeRemover
	c      *Collector
	now    time.Time
	scope  layout.Scope
	userWD string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	l, err := layout.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &env{l: l, o: &fakeOracle{status: map[string]Status{}}, r: &fakeRemover{}, now: t0,
		scope: layout.Scope{Name: "w", ID: "01936f4e-8a1b-7c3d-9e2f-0a1b2c3d4e5f"}, userWD: t.TempDir()}
	l.SetClock(func() time.Time { return e.now })
	e.c = &Collector{Layout: l, Oracle: e.o, Remover: e.r, DaemonID: "d1", Now: func() time.Time { return e.now },
		Protected: []string{e.userWD}}
	return e
}

// used creates a run folder for id, runs it once (owner d1) and leaves content.
func (e *env) used(t *testing.T, id, daemon string) layout.Entry {
	t.Helper()
	en, err := e.l.Resolve(e.scope, layout.Subject{Type: "story", ID: id, Key: "K"}, "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := e.l.Acquire(en.Dir, layout.Owner{DaemonID: daemon})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(en.Dir.Workdir(), "main.go"), []byte("package main"), 0o644)
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	return en
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestCollectorCleansFinishedAfter24h(t *testing.T) {
	e := newEnv(t)
	en := e.used(t, "aaaa-00000001", "d1")
	e.o.status["aaaa-00000001"] = Status{Kind: Finished, FinishedAt: t0}

	e.now = t0.Add(23 * time.Hour)
	res, err := e.c.RunOnce(context.Background())
	if err != nil || len(res) != 1 || res[0].Removed || !exists(en.Dir.Path) {
		t.Fatalf("too early: %+v %v", res, err)
	}
	e.now = t0.Add(25 * time.Hour)
	res, _ = e.c.RunOnce(context.Background())
	if !res[0].Removed || res[0].Err != nil || exists(en.Dir.Path) {
		t.Fatalf("not cleaned: %+v", res)
	}
	if len(e.r.removed) != 1 || e.r.removed[0] != en.Dir.Workdir() {
		t.Fatalf("worktree remover calls %v", e.r.removed)
	}
	if _, ok, _ := e.l.Lookup(e.scope, en.Subject, en.AgentID); ok {
		t.Fatal("mapping kept")
	}
}

func TestCollectorNeverTouchesLiveOwner(t *testing.T) {
	e := newEnv(t)
	en := e.used(t, "aaaa-00000002", "d1")
	e.o.status["aaaa-00000002"] = Status{Kind: Finished, FinishedAt: t0}
	lease, err := e.l.Acquire(en.Dir, layout.Owner{DaemonID: "d1"}) // a run is in progress
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	e.now = t0.Add(60 * 24 * time.Hour)
	res, _ := e.c.RunOnce(context.Background())
	if res[0].Removed || res[0].Decision.Reason != "owner alive" || !exists(en.Dir.Path) {
		t.Fatalf("%+v", res)
	}
	if e.o.asked != 0 {
		t.Fatal("asked the server about a live folder")
	}
}

func TestCollectorLeavesForeignFoldersAlone(t *testing.T) {
	e := newEnv(t)
	en := e.used(t, "aaaa-00000003", "another-daemon")
	e.o.status["aaaa-00000003"] = Status{Kind: Finished, FinishedAt: t0}
	e.now = t0.Add(60 * 24 * time.Hour)
	res, _ := e.c.RunOnce(context.Background())
	if res[0].Removed || !exists(en.Dir.Path) {
		t.Fatalf("%+v", res)
	}
}

func TestCollectorPersists404Clock(t *testing.T) {
	e := newEnv(t)
	en := e.used(t, "aaaa-00000004", "d1")
	e.o.status["aaaa-00000004"] = Status{Kind: NotFound}

	e.now = t0.Add(time.Hour)
	if res, _ := e.c.RunOnce(context.Background()); res[0].Removed {
		t.Fatal("cleaned at the first 404")
	}
	// The daemon restarts: a fresh collector keeps the first-404 time.
	c2 := *e.c
	e.now = t0.Add(72 * time.Hour)
	if res, _ := c2.RunOnce(context.Background()); res[0].Removed {
		t.Fatal("cleaned before 72h")
	}
	// A network error in between does not count as a 404 nor reset it.
	e.o.err = errors.New("timeout")
	e.now = t0.Add(80 * time.Hour)
	if res, _ := c2.RunOnce(context.Background()); res[0].Removed {
		t.Fatal("cleaned on a network error")
	}
	e.o.err = nil
	res, _ := c2.RunOnce(context.Background())
	if !res[0].Removed || exists(en.Dir.Path) {
		t.Fatalf("not cleaned after 72h of 404: %+v", res)
	}
}

func TestCollectorRefusesProtectedPaths(t *testing.T) {
	e := newEnv(t)
	en := e.used(t, "aaaa-00000005", "d1")
	e.o.status["aaaa-00000005"] = Status{Kind: Finished, FinishedAt: t0}
	// Misconfiguration: the user's checkout lives inside the run folder.
	e.c.Protected = append(e.c.Protected, filepath.Join(en.Dir.Workdir(), "nested"))
	e.now = t0.Add(48 * time.Hour)
	res, _ := e.c.RunOnce(context.Background())
	if res[0].Removed || res[0].Err == nil || !exists(en.Dir.Path) || len(e.r.removed) != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestCollectorRemovesEmptyUnownedFolder(t *testing.T) {
	e := newEnv(t)
	en, _ := e.l.Resolve(e.scope, layout.Subject{Type: "story", ID: "aaaa-00000006"}, "agent-1")
	// A folder just resolved, whose run has not acquired it yet, survives.
	if res, _ := e.c.RunOnce(context.Background()); res[0].Removed || !exists(en.Dir.Path) {
		t.Fatalf("fresh folder removed: %+v", res)
	}
	e.now = t0.Add(25 * time.Hour)
	res, _ := e.c.RunOnce(context.Background())
	if !res[0].Removed || exists(en.Dir.Path) || len(e.r.removed) != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestWithin(t *testing.T) {
	for _, tc := range []struct {
		p, base string
		want    bool
	}{
		{"/a/b", "/a", true}, {"/a", "/a", true}, {"/ab", "/a", false}, {"/a", "/a/b", false}, {"/a/..b", "/a", true},
	} {
		if got := within(tc.p, tc.base); got != tc.want {
			t.Errorf("within(%q,%q)=%v", tc.p, tc.base, got)
		}
	}
}
