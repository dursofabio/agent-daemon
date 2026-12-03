//go:build unix

package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dursofabio/agent-daemon/workspace/gitx"
	"github.com/dursofabio/agent-daemon/workspace/inject"
	"github.com/dursofabio/agent-daemon/workspace/layout"
	"github.com/dursofabio/agent-daemon/workspace/worktree"
)

// FinalizeOptions says what to do with the agent's uncommitted changes.
type FinalizeOptions struct {
	// AutoCommit commits them on the branch; otherwise they go under the
	// hidden leftovers ref. New files that look like secrets and changes
	// over the limits are never auto-committed (see Outcome).
	AutoCommit bool
	// Message of the auto-commit; default "agentd: uncommitted changes".
	Message string
	// LeftoversKey names the leftovers ref; default the run id.
	LeftoversKey string
}

// Outcome is what to report in the `branch` field (ARP §11) and why.
type Outcome struct {
	// Branch is always set, even when Finalize fails.
	Branch   string
	Head     string // branch head after finalize ("" if unknown)
	Baseline string
	HasWork  bool // Head differs from Baseline
	// AutoCommit is the commit of the uncommitted changes, if any.
	AutoCommit string
	// LeftoversRef/Leftovers hold uncommitted changes not on the branch. The
	// ref is local: it is never pushed.
	LeftoversRef, Leftovers string
	// Secrets lists new files (worktree-relative) matching the secret
	// denylist: kept out of the branch, saved only in the leftovers ref.
	Secrets []string
	// OverLimit: AutoCommit was asked but the uncommitted changes exceed the
	// limits, so nothing was auto-committed and everything is in the
	// leftovers ref. OverLimitReason says why. Finalize does not fail.
	OverLimit       bool
	OverLimitReason string
	// Cleanup is the internal commit that removed injected files (and the
	// brief block) the agent had committed itself, if any.
	Cleanup string
	// InjectConflicts lists injected files (worktree-relative) whose brief
	// block the agent edited or removed: the original was restored and the
	// agent's version is saved in InjectConflictsRef, a local hidden ref
	// (never pushed) whose commit sits on top of the branch head.
	InjectConflicts    []string
	InjectConflictsRef string
	// Worktree is the worktree root (kept on disk until GC).
	Worktree string
	// BaselineLost: Head no longer contains Baseline (the agent reset,
	// rebased or squashed the branch away from the starting state, which may
	// hold the developer's uncommitted edits). The branch is not deliverable:
	// fail the run with BaselineErr (failure_reason workspace_error) instead
	// of reporting it. BaselineLostRef pins the head; Finalize does not fail.
	BaselineLost    bool
	BaselineLostRef string
}

// Deliverable reports whether the branch can be reported as the run's work
// (ARP §11): it moved past the baseline and still contains it.
func (o *Outcome) Deliverable() bool {
	return o != nil && o.HasWork && !o.BaselineLost
}

// BaselineErr returns, when the baseline was lost, an error matching
// ErrBaselineLost and ErrWorkspace (FailureReason gives workspace_error)
// whose message explains what happened and where the head is saved; nil
// otherwise.
func (o *Outcome) BaselineErr() error {
	if o == nil || !o.BaselineLost {
		return nil
	}
	return wrap("finalize", worktree.BaselineLostError(o.Branch, o.Baseline, o.Head, o.BaselineLostRef))
}

// Finalize ends the run on every exit (success, failure, cancellation),
// even with a cancelled ctx: injected files come out first (the agent's own
// edits to the brief file stay, see inject.Withdraw), then the agent's
// uncommitted work is committed or saved, injected files and brief blocks
// the agent committed are removed from the branch by a follow-up commit,
// agent versions that could not be kept in place are saved under a hidden
// ref, the run's temporary directory is deleted and the lease is released.
// It is idempotent. The Outcome is returned even with an error.
func (r *Run) Finalize(ctx context.Context, opts FinalizeOptions) (*Outcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return r.outcome, r.err
	}
	r.done = true
	r.outcome, r.err = r.finalize(ctx, opts)
	if r.err != nil {
		r.err = wrap("finalize", r.err)
		r.m.log.Warn("workspace: finalize", "run_id", r.runID, "err", r.err)
	}
	return r.outcome, r.err
}

func (r *Run) finalize(ctx context.Context, opts FinalizeOptions) (*Outcome, error) {
	ctx, cancel := detached(ctx)
	defer cancel()
	m, rec := r.m, r.rec
	out := &Outcome{Branch: rec.Branch, Baseline: rec.Baseline, Worktree: rec.WorktreeDir}
	var errs []error

	// 1. Injected files out, before anything is committed.
	withdrawn := true
	if err := r.inj.Withdraw(ctx); err != nil {
		errs = append(errs, err)
		withdrawn = false
	}
	removeMCPFiles(r.Dir)

	// 2. The agent's uncommitted work.
	key := opts.LeftoversKey
	if key == "" {
		key = rec.RunID
	}
	res, err := m.wt.Finalize(ctx, worktree.FinalizeRequest{
		Dir: rec.WorktreeDir, Branch: rec.Branch, AutoCommit: opts.AutoCommit,
		Message: opts.Message, LeftoversKey: key, Exclude: excluded(rec, withdrawn),
	})
	if res != nil {
		out.Head, out.HasWork, out.AutoCommit = res.Head, res.HasWork, res.AutoCommit
		out.LeftoversRef, out.Leftovers = res.LeftoversRef, res.Leftovers
		out.Secrets, out.OverLimit, out.OverLimitReason = res.Secrets, res.OverLimit, res.OverLimitReason
		out.BaselineLost, out.BaselineLostRef = res.BaselineLost, res.BaselineLostRef
		if res.BaselineLost {
			m.log.Warn("workspace: branch no longer contains its baseline", "run_id", r.runID,
				"branch", res.Branch, "baseline", res.Baseline, "head", res.Head, "ref", res.BaselineLostRef)
		}
		if len(res.Secrets) > 0 {
			m.log.Warn("workspace: files that look like secrets kept out of the branch", "run_id", r.runID,
				"files", res.Secrets, "ref", res.LeftoversRef)
		}
		if res.OverLimit {
			m.log.Warn("workspace: uncommitted changes not auto-committed", "run_id", r.runID,
				"reason", res.OverLimitReason, "ref", res.LeftoversRef)
		}
		if res.Baseline != "" {
			out.Baseline = res.Baseline
		}
	}
	if err != nil {
		errs = append(errs, err)
	}

	// 3. Injected files the agent committed itself.
	if res != nil {
		c, err := m.scrub(ctx, rec, res.HeadOnBranch)
		if err != nil {
			errs = append(errs, err)
		} else if c != "" {
			out.Cleanup, out.Head = c, c
			out.HasWork = out.Head != out.Baseline
		}
	}

	// 4. The agent's versions of injected files that Withdraw replaced.
	ref, paths, err := m.saveConflicts(ctx, r.Dir, rec, key)
	if err != nil {
		errs = append(errs, err)
	}
	out.InjectConflictsRef, out.InjectConflicts = ref, paths

	// 5. The temporary directory: a failure is left to Startup or GC.
	if err := m.removeTempDirs(r.Dir); err != nil {
		m.log.Warn("workspace: removing the temporary directory", "run_id", r.runID, "err", err)
	}

	// 6. A record left unfinalized is settled by Startup or GC later.
	if len(errs) == 0 {
		rec.Finalized = true
	}
	if err := m.saveRecord(r.Dir, rec); err != nil {
		errs = append(errs, err)
	}
	if err := r.lease.Release(); err != nil {
		errs = append(errs, err)
	}
	return out, errors.Join(errs...)
}

// settle finalizes a run that never finalized (crash, failed finalize):
// injected files restored, uncommitted work into leftovers, injected files
// the agent committed removed from the branch. The caller holds the folder's
// lock.
//
// why names the pass in the leftovers ref (<run id>-<why>-<time>), so passes
// never overwrite each other's leftovers.
func (m *Manager) settle(ctx context.Context, dir layout.RunDir, rec *record, why string) error {
	ctx, cancel := detached(ctx)
	defer cancel()
	if err := inject.Recover(ctx, dir.StateDir(), m.git); err != nil {
		return err
	}
	removeMCPFiles(dir)
	if err := m.removeTempDirs(dir); err != nil {
		m.log.Warn("workspace: removing temporary directories", "dir", dir.Path, "err", err)
	}
	if isWorktree(rec.WorktreeDir) {
		key := rec.RunID + "-" + why + "-" + m.now().UTC().Format("20060102T150405.000Z")
		res, err := m.wt.Finalize(ctx, worktree.FinalizeRequest{
			Dir: rec.WorktreeDir, Branch: rec.Branch, Exclude: excluded(rec, true),
			LeftoversKey: key,
		})
		if err != nil {
			return err
		}
		if res.LeftoversRef != "" {
			m.log.Info("workspace: uncommitted work saved", "dir", rec.WorktreeDir, "ref", res.LeftoversRef)
		}
		if _, err := m.scrub(ctx, rec, res.HeadOnBranch); err != nil {
			return err
		}
		ref, paths, err := m.saveConflicts(ctx, dir, rec, key)
		if err != nil {
			return err
		}
		if ref != "" {
			m.log.Warn("workspace: agent's versions of injected files saved", "dir", rec.WorktreeDir, "files", paths, "ref", ref)
		}
	}
	rec.Finalized = true
	return m.saveRecord(dir, rec)
}

// excluded returns the files the injector created that must stay out of
// the commit of the agent's uncommitted work: all of them, except a brief
// file that, after a successful withdraw, holds only the agent's own content
// (no block): that is the agent's work.
func excluded(rec *record, withdrawn bool) []string {
	if !withdrawn {
		return rec.Created
	}
	var out []string
	for _, p := range rec.Created {
		if slices.Contains(rec.Briefs, p) {
			fp := filepath.Join(rec.WorktreeDir, filepath.FromSlash(p))
			if fi, err := os.Lstat(fp); err == nil && fi.Mode().IsRegular() {
				if data, err := os.ReadFile(fp); err == nil && !bytes.Contains(data, []byte(inject.BeginMarker)) {
					continue
				}
			}
		}
		out = append(out, p)
	}
	return out
}

// scrub removes from the branch what the daemon injected and the agent
// committed: files the injector created (skip-worktree cannot hide untracked
// files from "git add -A") and the brief block. In a brief file only the
// block goes (inject.Unrender): the agent's own content stays, and a tracked
// brief file stripped back to its starting bytes gets its starting blob.
// When the block cannot be located, the file reverts to its starting
// version (or is removed if the daemon created it). It adds one internal
// commit, built with a private index (git runs with hooks disabled), and
// moves the branch only if it did not move meanwhile. Earlier commits of the
// agent keep them in history; the branch's final tree does not.
func (m *Manager) scrub(ctx context.Context, rec *record, headOnBranch bool) (string, error) {
	if len(rec.Created) == 0 && len(rec.Modified) == 0 {
		return "", nil
	}
	dir := rec.WorktreeDir
	branchRef := "refs/heads/" + rec.Branch
	head, err := m.git.Run(ctx, dir, "rev-parse", "--verify", "--quiet", "--end-of-options", branchRef+"^{commit}")
	if err != nil {
		if gitx.ExitCode(err) == 1 {
			return "", nil // branch gone
		}
		return "", err
	}
	if head == rec.StartHead {
		return "", nil
	}

	// index-info lines: "<mode> <oid>\t<path>"; mode 0 removes the path.
	var info bytes.Buffer
	zero := strings.Repeat("0", len(head))
	n := 0
	put := func(mode, oid, p string) {
		fmt.Fprintf(&info, "%s %s\t%s\x00", mode, oid, p)
		n++
	}
	created, err := m.lsTree(ctx, dir, head, rec.Created)
	if err != nil {
		return "", err
	}
	for _, p := range rec.Created {
		cur, ok := created[p]
		if !ok {
			continue
		}
		if slices.Contains(rec.Briefs, p) {
			blob, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Args: []string{"cat-file", "blob", cur.oid}})
			if err != nil {
				return "", err
			}
			if !bytes.Contains(blob, []byte(inject.BeginMarker)) {
				continue // the agent's own file, without our block
			}
			if out, ok := inject.Unrender(blob, nil); ok && len(bytes.TrimSpace(out)) > 0 {
				oid, err := m.hashBlob(ctx, dir, out)
				if err != nil {
					return "", err
				}
				put(cur.mode, oid, p)
				continue
			}
		}
		put("0", zero, p)
	}
	if len(rec.Modified) > 0 {
		now, err := m.lsTree(ctx, dir, head, rec.Modified)
		if err != nil {
			return "", err
		}
		before, err := m.lsTree(ctx, dir, rec.StartHead, rec.Modified)
		if err != nil {
			return "", err
		}
		for _, p := range rec.Modified {
			cur, ok := now[p]
			if !ok || cur == before[p] {
				continue
			}
			blob, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Args: []string{"cat-file", "blob", cur.oid}})
			if err != nil {
				return "", err
			}
			if !bytes.Contains(blob, []byte(inject.BeginMarker)) {
				continue // the agent's own edit, without our block
			}
			b, had := before[p]
			var orig []byte
			if had {
				if orig, err = m.git.Exec(ctx, gitx.Cmd{Dir: dir, Args: []string{"cat-file", "blob", b.oid}}); err != nil {
					return "", err
				}
			}
			if out, ok := inject.Unrender(blob, orig); ok && !bytes.Equal(out, orig) {
				if bytes.Equal(out, blob) {
					continue // the block is the user's own, unchanged
				}
				oid, err := m.hashBlob(ctx, dir, out)
				if err != nil {
					return "", err
				}
				put(cur.mode, oid, p)
				continue
			}
			if had {
				put(b.mode, b.oid, p)
			} else {
				put("0", zero, p)
			}
		}
	}
	if n == 0 {
		return "", nil
	}

	tmp, err := os.MkdirTemp("", "agentd-scrub-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Env: env, Args: []string{"read-tree", head}}); err != nil {
		return "", err
	}
	if _, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Env: env, Args: []string{"update-index", "-z", "--index-info"}, Stdin: info.Bytes()}); err != nil {
		return "", err
	}
	tree, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Env: env, Args: []string{"write-tree"}})
	if err != nil {
		return "", err
	}
	c, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Env: m.identityEnv(), Args: []string{
		"commit-tree", strings.TrimSpace(string(tree)), "-p", head, "-m", "agentd: remove files injected by the daemon",
	}})
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(c))
	if _, err := m.git.Run(ctx, dir, "update-ref", "-m", "agentd: remove injected files", branchRef, commit, head); err != nil {
		return "", err
	}
	m.log.Info("workspace: removed injected files committed by the agent", "branch", rec.Branch, "commit", commit)
	if headOnBranch {
		// Keep the worktree's own index in line with the new HEAD.
		if _, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Args: []string{"update-index", "-z", "--index-info"}, Stdin: info.Bytes()}); err != nil {
			return commit, fmt.Errorf("cleanup commit %s done, but the worktree index was not updated: %w", commit, err)
		}
	}
	return commit, nil
}

func (m *Manager) identityEnv() []string {
	return []string{
		"GIT_AUTHOR_NAME=" + m.id.Name, "GIT_AUTHOR_EMAIL=" + m.id.Email,
		"GIT_COMMITTER_NAME=" + m.id.Name, "GIT_COMMITTER_EMAIL=" + m.id.Email,
	}
}

// hashBlob stores data as a blob, byte for byte (no filters).
func (m *Manager) hashBlob(ctx context.Context, dir string, data []byte) (string, error) {
	out, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Args: []string{"hash-object", "-w", "--no-filters", "--stdin"}, Stdin: data})
	return strings.TrimSpace(string(out)), err
}

// saveConflicts preserves the agent's versions of injected files that
// Withdraw replaced with the original (inject.Conflicts): a commit on top of
// the branch head (HEAD if the branch is gone) with those files at their
// paths, under the local hidden ref
// RefLeftovers<branch>/<key>-inject-conflicts. A later pass with the same
// key stacks its commit on the existing one. The saved copies in the state
// dir are deleted only once the ref points at them, so a failure is retried
// by the next settle. It returns the ref and the worktree-relative paths.
func (m *Manager) saveConflicts(ctx context.Context, d layout.RunDir, rec *record, key string) (string, []string, error) {
	cs, err := inject.Conflicts(d.StateDir())
	if err != nil || len(cs) == 0 || !isWorktree(rec.WorktreeDir) {
		return "", nil, err
	}
	dir := rec.WorktreeDir
	ref := worktree.RefLeftovers + rec.Branch + "/" + key + "-inject-conflicts"
	if _, err := m.git.Run(ctx, dir, "check-ref-format", ref); err != nil {
		return "", nil, fmt.Errorf("invalid conflicts ref %q", ref)
	}
	base := ""
	for _, r := range []string{ref, "refs/heads/" + rec.Branch, "HEAD"} {
		c, err := m.git.Run(ctx, dir, "rev-parse", "--verify", "--quiet", "--end-of-options", r+"^{commit}")
		if err == nil {
			base = c
			break
		}
		if gitx.ExitCode(err) != 1 {
			return "", nil, err
		}
	}
	if base == "" {
		return "", nil, fmt.Errorf("no commit to save the agent's versions of injected files on in %s", dir)
	}
	top := canon(dir)
	var info bytes.Buffer
	var paths []string
	for _, c := range cs {
		rel, err := filepath.Rel(top, canon(c.Path))
		if err != nil || !filepath.IsLocal(rel) {
			if rel, err = filepath.Rel(dir, c.Path); err != nil || !filepath.IsLocal(rel) {
				m.log.Warn("workspace: injected file outside the worktree", "path", c.Path)
				continue
			}
		}
		rel = filepath.ToSlash(rel)
		oid, err := m.hashBlob(ctx, dir, c.Data)
		if err != nil {
			return "", nil, err
		}
		fmt.Fprintf(&info, "100644 %s\t%s\x00", oid, rel) // later versions win
		if !slices.Contains(paths, rel) {
			paths = append(paths, rel)
		}
	}
	if len(paths) > 0 {
		tmp, err := os.MkdirTemp("", "agentd-conflicts-")
		if err != nil {
			return "", nil, err
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
		if _, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Env: env, Args: []string{"read-tree", base}}); err != nil {
			return "", nil, err
		}
		if _, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Env: env, Args: []string{"update-index", "-z", "--index-info"}, Stdin: info.Bytes()}); err != nil {
			return "", nil, err
		}
		tree, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Env: env, Args: []string{"write-tree"}})
		if err != nil {
			return "", nil, err
		}
		c, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Env: m.identityEnv(), Args: []string{
			"commit-tree", strings.TrimSpace(string(tree)), "-p", base, "-m", "agentd: agent's versions of injected files",
		}})
		if err != nil {
			return "", nil, err
		}
		if _, err := m.git.Run(ctx, dir, "update-ref", "-m", "agentd: inject conflicts", ref, strings.TrimSpace(string(c))); err != nil {
			return "", nil, err
		}
		m.log.Warn("workspace: the agent edited the daemon's block; its versions are saved", "files", paths, "ref", ref)
	} else {
		ref = ""
	}
	return ref, paths, inject.ClearConflicts(d.StateDir())
}
