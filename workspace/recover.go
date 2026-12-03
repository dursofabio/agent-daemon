//go:build unix

package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dursofabio/agent-daemon/workspace/gc"
	"github.com/dursofabio/agent-daemon/workspace/inject"
	"github.com/dursofabio/agent-daemon/workspace/layout"
)

// Startup is the crash recovery to run before anything else. For every run
// folder of this daemon whose owner is dead (a live owner is never touched,
// the folder's lock is held while recovering):
// injected files are restored, stale MCP configs and temporary directories
// deleted, and a worktree
// that was never finalized is finalized into leftovers (never committed on
// the branch, never deleted). Folders are processed independently; the
// errors are joined.
func (m *Manager) Startup(ctx context.Context) error {
	entries, err := m.layout.Entries()
	if err != nil {
		return wrap("startup", err)
	}
	var errs []error
	for _, e := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := m.recoverFolder(ctx, e.Dir); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", e.Dir.Path, err))
		}
	}
	return wrap("startup", errors.Join(errs...))
}

func (m *Manager) recoverFolder(ctx context.Context, dir layout.RunDir) error {
	owner, err := layout.ReadOwner(dir)
	if err != nil {
		return err
	}
	if owner == nil || owner.DaemonID != m.cfg.DaemonID {
		return nil // never ours, or another daemon's
	}
	// The lock alone: .task_owner is not rewritten, so the folder's last
	// use (for GC) stays the crashed run's, not this restart's.
	lk, err := layout.TryLock(dir)
	if errors.Is(err, layout.ErrBusy) {
		return nil // alive: not ours to touch
	}
	if err != nil {
		return err
	}
	defer lk.Unlock()
	rec, err := readRecord(dir)
	if err != nil {
		return err
	}
	if rec != nil && !rec.Finalized {
		m.log.Info("workspace: recovering an unfinalized run", "dir", dir.Path, "run_id", rec.RunID, "branch", rec.Branch)
		return m.settle(ctx, dir, rec, "recovered")
	}
	// A finalized run may still have a manifest if its Withdraw failed.
	return m.settleFiles(ctx, dir, rec)
}

// GC returns a collector over this daemon's run folders. The oracle answers
// about subjects (the server). The mapped checkouts are protected: a run
// folder overlapping one is never removed.
func (m *Manager) GC(oracle gc.Oracle) *gc.Collector {
	var protected []string
	for _, p := range m.cfg.Repos {
		if p != "" {
			protected = append(protected, p)
		}
	}
	return &gc.Collector{
		Layout:    m.layout,
		Oracle:    oracle,
		Remover:   remover{m},
		DaemonID:  m.cfg.DaemonID,
		Protected: protected,
		Now:       m.now,
	}
}

// remover implements gc.Remover. The collector already holds the folder's
// lock, so it never locks.
type remover struct{ m *Manager }

// RemoveWorktree saves whatever the worktree still holds (injected files
// restored, uncommitted changes into leftovers) and then unregisters and
// deletes it. It refuses a worktree whose repository is no longer mapped:
// the user's checkout is only ever touched through a configured mapping.
func (rm remover) RemoveWorktree(ctx context.Context, workdir string) error {
	m := rm.m
	dir := layout.RunDir{Path: filepath.Dir(workdir)}
	if err := m.layout.CheckRunDir(dir.Path); err != nil {
		return err
	}
	rec, err := readRecord(dir)
	if err != nil {
		return err
	}
	if rec == nil {
		if empty, _ := isEmpty(workdir); empty {
			return nil
		}
		return fmt.Errorf("%w: %s has content but no run record", ErrInvalid, workdir)
	}
	if !m.mapped(rec.RepoPath) {
		return fmt.Errorf("%w: repository %s of %s is no longer mapped", ErrRepoNotMapped, rec.RepoPath, workdir)
	}
	if !isWorktree(rec.WorktreeDir) {
		if err := m.settleFiles(ctx, dir, rec); err != nil {
			return err
		}
		if empty, _ := isEmpty(rec.WorktreeDir); empty {
			return nil
		}
		return fmt.Errorf("%w: %s is not a linked worktree", ErrInvalid, rec.WorktreeDir)
	}
	// Finalized or not, a last pass into leftovers (a no-op when clean).
	if err := m.settle(ctx, dir, rec, "gc"); err != nil {
		return err
	}
	return m.wt.Remove(ctx, rec.RepoPath, rec.WorktreeDir)
}

// settleFiles restores injected files, drops MCP configs and temporary
// directories, and saves the agent's versions of injected files Recover had
// to overwrite (rec may be nil: they then stay in the state dir).
func (m *Manager) settleFiles(ctx context.Context, dir layout.RunDir, rec *record) error {
	ctx, cancel := detached(ctx)
	defer cancel()
	removeMCPFiles(dir)
	if err := m.removeTempDirs(dir); err != nil {
		m.log.Warn("workspace: removing temporary directories", "dir", dir.Path, "err", err)
	}
	if err := inject.Recover(ctx, dir.StateDir(), m.git); err != nil {
		return err
	}
	if rec == nil {
		return nil
	}
	_, _, err := m.saveConflicts(ctx, dir, rec, rec.RunID+"-recovered-"+m.now().UTC().Format("20060102T150405.000Z"))
	return err
}

// mapped reports whether a repository top level is one of the configured
// checkouts (a configured path may be a subdirectory of it).
func (m *Manager) mapped(repo string) bool {
	top := canon(repo)
	for _, p := range m.cfg.Repos {
		if p == "" {
			continue
		}
		if c := canon(p); c == top || strings.HasPrefix(c, top+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func canon(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

func isEmpty(dir string) (bool, error) {
	des, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	return len(des) == 0, err
}
