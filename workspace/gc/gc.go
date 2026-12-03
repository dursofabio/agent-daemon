// Package gc decides when a run folder can go, and removes it.
//
// Rules (docs/ARCHITETTURA-librerie.md §4):
//   - a pass every 2 hours;
//   - subject finished + 24h → full cleanup;
//   - hard limit: 14 days since the folder was last used, whatever the server
//     says (the agent's work is already in the user's repo: finalize commits
//     leftovers to the branch or a hidden ref);
//   - a 404 from the server may only mean "access lost": wait 72h from the
//     first 404 (persisted across restarts) before cleaning;
//   - a folder whose owner lock is alive is never touched;
//   - a folder with unknown ownership (no .task_owner, or another daemon's)
//     is left alone if it has content;
//   - the user's local checkout is never touched: only canonical run folders
//     under the layout root are removed, never one containing or inside a
//     protected path, and symlinks are never followed.
//
// Repo cache expiry (30 days unused) is phase 2 and not handled here.
//
// Decide is a pure function; Collector wires it to the disk, the server and
// the worktree remover.
package gc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dursofabio/agent-daemon/workspace/layout"
)

// Timing parameters.
const (
	Interval      = 2 * time.Hour
	FinishedGrace = 24 * time.Hour
	HardLimit     = 14 * 24 * time.Hour
	NotFoundGrace = 72 * time.Hour
)

// Kind is the server's view of a subject.
type Kind int

const (
	// Unknown: not asked, or the answer could not be obtained.
	Unknown Kind = iota
	// Active: the subject is not finished (runs may follow).
	Active
	// Finished: the subject is done (closed, merged...).
	Finished
	// NotFound: the server answered 404. It may only mean "access lost".
	NotFound
)

// Status is the oracle's answer.
type Status struct {
	Kind       Kind
	FinishedAt time.Time // for Finished; zero = unknown
}

// Oracle answers about subjects; the daemon implements it by asking the
// server. Network errors must be returned as errors, never as NotFound.
type Oracle interface {
	SubjectStatus(ctx context.Context, scope layout.Scope, sub layout.Subject) (Status, error)
}

// Remover unregisters and deletes the linked worktree at workdir from the
// user's repository (git worktree remove + prune), without touching the
// user's own checkout. Implemented by the worktree package.
//
// GC may call it on a worktree that was never finalized (the daemon died
// mid-run: .task_owner has no released_at). Such a worktree can hold agent
// work that never reached the branch or the hidden ref: the implementation
// must snapshot leftovers (or refuse when dirty), never force them away.
type Remover interface {
	RemoveWorktree(ctx context.Context, workdir string) error
}

// Action is the outcome of a decision.
type Action int

const (
	Keep Action = iota
	Clean
)

func (a Action) String() string {
	if a == Clean {
		return "clean"
	}
	return "keep"
}

// Input is everything Decide looks at.
type Input struct {
	Liveness      layout.Liveness
	OwnerKnown    bool // .task_owner exists and names this daemon
	HasContent    bool
	CreatedAt     time.Time // when the path was frozen (layout.Entry.CreatedAt)
	LastUsed      time.Time
	Status        Status
	StatusErr     error
	NotFoundSince time.Time // first 404 seen, zero if none
}

// Decision is what to do, why, and the 404 marker to persist.
type Decision struct {
	Action        Action
	Reason        string
	NotFoundSince time.Time
}

// Decide applies the rules. It never returns Clean for a live owner or for an
// unowned folder with content.
func Decide(now time.Time, in Input) Decision {
	keep := func(reason string) Decision {
		return Decision{Action: Keep, Reason: reason, NotFoundSince: in.NotFoundSince}
	}
	switch {
	case in.Liveness == layout.Alive:
		return keep("owner alive")
	case !in.OwnerKnown && in.HasContent:
		return keep("unknown ownership, has content")
	case !in.OwnerKnown && now.Sub(in.CreatedAt) < FinishedGrace:
		// Resolve creates the folder before the run acquires it.
		return keep("unowned and empty, recently created")
	case !in.OwnerKnown:
		return Decision{Action: Clean, Reason: "unowned and empty"}
	case !in.LastUsed.IsZero() && now.Sub(in.LastUsed) >= HardLimit:
		return Decision{Action: Clean, Reason: "unused for 14 days"}
	case in.StatusErr != nil:
		return keep("status unavailable: " + in.StatusErr.Error())
	}
	switch in.Status.Kind {
	case NotFound:
		since := in.NotFoundSince
		if since.IsZero() {
			since = now
		}
		if now.Sub(since) >= NotFoundGrace {
			return Decision{Action: Clean, Reason: "not found on the server for 72h"}
		}
		return Decision{Action: Keep, Reason: "not found on the server, waiting 72h", NotFoundSince: since}
	case Finished:
		// From the later of finish and last use: a run after the finish
		// (a follow-up) restarts the grace period.
		from := in.Status.FinishedAt
		if in.LastUsed.After(from) {
			from = in.LastUsed
		}
		if !from.IsZero() && now.Sub(from) >= FinishedGrace {
			return Decision{Action: Clean, Reason: "finished for 24h"}
		}
		return Decision{Action: Keep, Reason: "finished recently"}
	case Active:
		return Decision{Action: Keep, Reason: "subject active"}
	default:
		return keep("status unknown")
	}
}

// Collector runs GC passes over a layout.
type Collector struct {
	Layout   *layout.Layout
	Oracle   Oracle
	Remover  Remover
	DaemonID string
	// Protected are the user's checkouts (and any other path to preserve):
	// a run folder equal to, containing, or inside one is never removed.
	Protected []string
	Now       func() time.Time // default time.Now
	// OnPass, if set, receives the outcome of every pass run by Run.
	OnPass func([]Result, error)
}

// Result is the outcome for one folder.
type Result struct {
	Entry    layout.Entry
	Decision Decision
	Removed  bool
	Err      error
}

const notFoundMarker = "gc-not-found"

// Run performs a pass now and then every Interval until ctx ends.
func (c *Collector) Run(ctx context.Context) error {
	t := time.NewTicker(Interval)
	defer t.Stop()
	for {
		res, err := c.RunOnce(ctx)
		if c.OnPass != nil {
			c.OnPass(res, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// RunOnce performs one pass and reports what it did for each folder.
func (c *Collector) RunOnce(ctx context.Context) ([]Result, error) {
	entries, err := c.Layout.Entries()
	if err != nil {
		return nil, err
	}
	out := make([]Result, 0, len(entries))
	for _, e := range entries {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		out = append(out, c.one(ctx, e))
	}
	return out, nil
}

func (c *Collector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Collector) gather(ctx context.Context, e layout.Entry, ask bool) (Input, *layout.Owner, error) {
	in := Input{CreatedAt: e.CreatedAt}
	var err error
	if in.Liveness, err = layout.Probe(e.Dir); err != nil {
		return in, nil, err
	}
	owner, err := layout.ReadOwner(e.Dir)
	if err != nil {
		owner = nil // unreadable: unknown ownership
	}
	in.OwnerKnown = owner != nil && owner.DaemonID == c.DaemonID
	if owner != nil {
		in.LastUsed = owner.LastUsed()
	}
	if in.HasContent, err = layout.HasContent(e.Dir); err != nil {
		return in, nil, err
	}
	in.NotFoundSince = readMarker(e.Dir)
	if ask && in.Liveness != layout.Alive && in.OwnerKnown {
		in.Status, in.StatusErr = c.Oracle.SubjectStatus(ctx, e.Scope, e.Subject)
	}
	return in, owner, nil
}

func (c *Collector) one(ctx context.Context, e layout.Entry) Result {
	r := Result{Entry: e}
	in, owner, err := c.gather(ctx, e, true)
	if err != nil {
		r.Err = err
		return r
	}
	r.Decision = Decide(c.now(), in)
	if r.Decision.Action == Keep {
		if !r.Decision.NotFoundSince.Equal(in.NotFoundSince) {
			r.Err = writeMarker(e.Dir, r.Decision.NotFoundSince)
		}
		return r
	}

	// Clean: take the lock so no run can start while we delete, then check
	// that nothing changed since the decision.
	lk, err := layout.TryLock(e.Dir)
	if err != nil {
		if errors.Is(err, layout.ErrBusy) {
			r.Decision = Decision{Action: Keep, Reason: "owner alive", NotFoundSince: in.NotFoundSince}
			return r
		}
		r.Err = err
		return r
	}
	defer lk.Unlock()
	again, owner2, err := c.gather(ctx, e, false)
	if err != nil {
		r.Err = err
		return r
	}
	if again.OwnerKnown != in.OwnerKnown || again.HasContent != in.HasContent ||
		(owner != nil) != (owner2 != nil) || (owner != nil && !owner.AcquiredAt.Equal(owner2.AcquiredAt)) {
		r.Decision = Decision{Action: Keep, Reason: "changed during the pass", NotFoundSince: in.NotFoundSince}
		return r
	}
	if err := c.guard(e.Dir); err != nil {
		r.Err = err
		return r
	}
	if in.HasContent {
		if c.Remover == nil {
			r.Err = errors.New("gc: no worktree remover configured")
			return r
		}
		if _, err := os.Lstat(e.Dir.Workdir()); err == nil {
			if err := c.Remover.RemoveWorktree(ctx, e.Dir.Workdir()); err != nil {
				r.Err = fmt.Errorf("gc: remove worktree: %w", err)
				return r
			}
		}
	}
	if err := c.Layout.Discard(e, lk); err != nil {
		r.Err = err
		return r
	}
	r.Removed = true
	return r
}

// guard refuses anything that is not a run folder of the layout or that
// overlaps a protected path.
func (c *Collector) guard(d layout.RunDir) error {
	if err := c.Layout.CheckRunDir(d.Path); err != nil {
		return err
	}
	for _, p := range c.Protected {
		canon, err := filepath.EvalSymlinks(p)
		if err != nil {
			canon = filepath.Clean(p)
		}
		if within(canon, d.Path) || within(d.Path, canon) {
			return fmt.Errorf("gc: %s overlaps protected path %s", d.Path, p)
		}
	}
	return nil
}

// within reports whether p is base or inside it.
func within(p, base string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func readMarker(d layout.RunDir) time.Time {
	data, err := os.ReadFile(filepath.Join(d.StateDir(), notFoundMarker))
	if err != nil {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	if err != nil {
		return time.Time{}
	}
	return t
}

func writeMarker(d layout.RunDir, t time.Time) error {
	p := filepath.Join(d.StateDir(), notFoundMarker)
	if t.IsZero() {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(d.StateDir(), 0o700); err != nil {
		return err
	}
	return layout.WriteFileAtomic(p, []byte(t.UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
}
