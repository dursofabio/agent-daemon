//go:build unix

// Package worktree turns the developer's local checkout into an isolated
// linked worktree for a run (mode local_worktree, ARP §6.5; architecture §4
// "Checkout locale dello sviluppatore").
//
// Guarantees:
//   - the user's index, index.lock, working tree, HEAD, branches and stash
//     are never touched: the snapshot of their current state is built with a
//     private copy of the index;
//   - every mutation of the repository holds a cross-process lock on the git
//     common directory;
//   - the baseline commit (snapshot or base ref) is pinned by a hidden ref, so
//     the agent's work is always baseline..branch, even after the user's gc;
//   - an existing branch is adopted only if its registered owner matches;
//   - untracked files that look like secrets (Config.SecretPatterns) are
//     never captured by the snapshot: the snapshot is refused instead, and
//     the developer adds them to .gitignore or removes them;
//   - finalize never loses work: uncommitted changes are committed on the
//     branch or stored under a hidden leftovers ref, and on failure the
//     worktree stays in place. New files that look like secrets, and changes
//     over the snapshot limits, are never auto-committed: they go to the
//     leftovers ref, which stays local;
//   - a branch that no longer contains its baseline is flagged
//     (Result.BaselineLost) instead of being reported as plain work: see
//     "Baseline lost" below;
//   - a stale registration of one of our worktrees (its directory deleted by
//     hand) is dropped by Prepare when it blocks the run's directory or
//     branch. Only registrations carrying our marker and not locked are
//     dropped; "git worktree prune" never runs, so the user's own stale
//     worktrees stay registered.
//
// # Baseline lost
//
// The agent's work is baseline..branch, and the baseline may be a snapshot
// of the developer's uncommitted edits. If the agent resets, rebases or
// squashes the branch so that the baseline is no longer an ancestor of its
// head, delivering the branch would silently revert those edits. Finalize
// then sets Result.BaselineLost (HasWork still says whether the head moved),
// saves the head under RefLeftovers+branch+"/"+key+"-baseline-lost"
// (Result.BaselineLostRef) and does not fail. The daemon must not report the
// branch as deliverable work: it should fail the run with failure_reason
// workspace_error, using the message of Result.BaselineErr (which matches
// ErrBaselineLost and ErrWorkspace). A later run continuing the branch keeps
// the same pinned baseline, so it keeps being reported as lost until the
// branch contains it again.
//
// Lesson 18 (remote set-head --auto) concerns the repo cache of the managed
// clone mode and is not applied here: local mode never fetches.
package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dursofabio/agent-daemon/workspace/gitx"
)

// Hidden ref namespaces.
const (
	RefLocalState = "refs/agentd/local-state/" // + branch: baseline commit
	RefOwner      = "refs/agentd/owner/"       // + branch: blob with the owner
	RefLeftovers  = "refs/agentd/leftovers/"   // + branch + "/" + key
)

// Snapshot limits (architecture §4). They also cap what finalize
// auto-commits.
const (
	DefaultMaxUntrackedFiles       = 2000
	DefaultMaxUntrackedBytes int64 = 200 << 20
)

// Identity signs the internal commits (snapshot, auto-commit, leftovers).
type Identity struct {
	Name  string
	Email string
}

// Config configures a Manager.
type Config struct {
	Git      *gitx.Git // default gitx.New(gitx.Options{})
	Identity Identity  // default agentd <agentd@localhost>
	// MaxUntrackedFiles and MaxUntrackedBytes bound the developer's untracked
	// files in a snapshot and the agent's uncommitted changes that finalize
	// may auto-commit.
	MaxUntrackedFiles int   // default DefaultMaxUntrackedFiles
	MaxUntrackedBytes int64 // default DefaultMaxUntrackedBytes
	// SecretPatterns is the secret denylist (see DefaultSecretPatterns for
	// the syntax). nil means DefaultSecretPatterns(); an empty, non-nil slice
	// disables the check. Files tracked by the repository are never checked.
	SecretPatterns []string
}

// CheckSecretPatterns reports a malformed pattern of a denylist.
func CheckSecretPatterns(patterns []string) error {
	_, err := newSecretMatcher(patterns)
	return err
}

// Manager prepares, finalizes and removes run worktrees.
type Manager struct {
	git      *gitx.Git
	id       Identity
	maxFiles int
	maxBytes int64
	secrets  secretMatcher
	// secretsErr is a malformed Config.SecretPatterns: Prepare fails with it,
	// finalize falls back to the defaults.
	secretsErr error
}

// New returns a Manager. A malformed Config.SecretPatterns makes every
// Prepare fail (validate it first with CheckSecretPatterns).
func New(cfg Config) *Manager {
	m := &Manager{git: cfg.Git, id: cfg.Identity, maxFiles: cfg.MaxUntrackedFiles, maxBytes: cfg.MaxUntrackedBytes}
	m.secrets, m.secretsErr = newSecretMatcher(cfg.SecretPatterns)
	if m.secretsErr != nil {
		m.secrets, _ = newSecretMatcher(nil)
	}
	if m.git == nil {
		m.git = gitx.New(gitx.Options{})
	}
	if m.id.Name == "" {
		m.id.Name = "agentd"
	}
	if m.id.Email == "" {
		m.id.Email = "agentd@localhost"
	}
	if m.maxFiles <= 0 {
		m.maxFiles = DefaultMaxUntrackedFiles
	}
	if m.maxBytes <= 0 {
		m.maxBytes = DefaultMaxUntrackedBytes
	}
	return m
}

// PrepareRequest describes the worktree of a run.
type PrepareRequest struct {
	// RepoPath is the developer's checkout mapped from repos[].key by the
	// daemon configuration. A subdirectory resolves to its top level.
	RepoPath string
	// Dir is the linked worktree directory to create. It must not exist, or
	// be an empty directory; its parent must exist. It may also be the
	// existing worktree of the same branch when Continue is set (reuse).
	Dir string
	// Branch is workspace.branch.name.
	Branch string
	// Continue is workspace.branch.continue.
	Continue bool
	// Owner is an opaque identity (e.g. "daemon_id/agent_id") recorded on
	// branches we create and required to match for adoption.
	Owner string
	// BaseRef is repos[].base_ref; used only when FromBaseRef is set.
	BaseRef string
	// FromBaseRef starts the branch from BaseRef instead of a snapshot of the
	// developer's current state.
	FromBaseRef bool
	// Subpath is workspace.subpath (monorepo subdirectory).
	Subpath string
}

// Prepared is the outcome of Prepare.
type Prepared struct {
	RepoTop   string // canonical top level of the developer's checkout
	CommonDir string // canonical git common directory
	Dir       string // canonical worktree root
	Workdir   string // Dir + subpath: where the agent runs
	Branch    string
	Baseline  string // the agent's work is Baseline..Branch
	Head      string // branch head when prepared
	Adopted   bool   // an existing branch was continued
	Reused    bool   // the existing worktree at Dir was reused
	// Snapshot is the snapshot commit when the branch was created from the
	// developer's state; equal to their HEAD when it was clean ("" with
	// FromBaseRef or on adoption).
	Snapshot string
}

type repoInfo struct {
	top, gitDir, commonDir, index string
}

func (m *Manager) inspect(ctx context.Context, dir string) (repoInfo, error) {
	out, err := m.git.Run(ctx, dir, "rev-parse", "--path-format=absolute",
		"--show-toplevel", "--absolute-git-dir", "--git-common-dir", "--git-path", "index")
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return repoInfo{}, err
		}
		return repoInfo{}, fmt.Errorf("%w: %s: %w", ErrNotRepo, dir, err)
	}
	f := strings.Split(out, "\n")
	if len(f) != 4 || f[0] == "" {
		return repoInfo{}, fmt.Errorf("%w: %s", ErrNotRepo, dir)
	}
	return repoInfo{top: canon(f[0]), gitDir: canon(f[1]), commonDir: canon(f[2]), index: f[3]}, nil
}

// openRepo validates a developer checkout path and inspects it.
func (m *Manager) openRepo(ctx context.Context, path string) (repoInfo, error) {
	p, err := ValidatePath(path)
	if err != nil {
		return repoInfo{}, err
	}
	r, err := m.inspect(ctx, p)
	if err != nil {
		return repoInfo{}, err
	}
	// The top level is what we snapshot: a dotfiles repository at $HOME
	// makes any unmapped subdirectory resolve to $HOME.
	if _, err := ValidatePath(r.top); err != nil {
		return repoInfo{}, err
	}
	return r, nil
}

func (m *Manager) identityEnv() []string {
	return []string{
		"GIT_AUTHOR_NAME=" + m.id.Name, "GIT_AUTHOR_EMAIL=" + m.id.Email,
		"GIT_COMMITTER_NAME=" + m.id.Name, "GIT_COMMITTER_EMAIL=" + m.id.Email,
	}
}

// resolve returns the commit a ref points to, or "" if it does not exist.
func (m *Manager) resolve(ctx context.Context, dir, ref string) (string, error) {
	out, err := m.git.Run(ctx, dir, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil {
		if gitx.ExitCode(err) == 1 {
			return "", nil
		}
		return "", err
	}
	return out, nil
}

func (m *Manager) checkBranchName(ctx context.Context, dir, branch string) error {
	if branch == "" || strings.HasPrefix(branch, "-") {
		return fmt.Errorf("%w: %q", ErrBadBranch, branch)
	}
	if _, err := m.git.Run(ctx, dir, "check-ref-format", "refs/heads/"+branch); err != nil {
		return fmt.Errorf("%w: %q", ErrBadBranch, branch)
	}
	return nil
}

func (m *Manager) readOwner(ctx context.Context, dir, branch string) (string, error) {
	out, err := m.git.Run(ctx, dir, "cat-file", "blob", RefOwner+branch)
	if err != nil {
		if gitx.ExitCode(err) == 128 { // missing ref
			if _, verr := m.git.Run(ctx, dir, "rev-parse", "--verify", "--quiet", RefOwner+branch); gitx.ExitCode(verr) == 1 {
				return "", nil
			}
		}
		return "", err
	}
	return out, nil
}

func (m *Manager) writeOwner(ctx context.Context, dir, branch, owner string) error {
	out, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Args: []string{"hash-object", "-w", "--stdin"}, Stdin: []byte(owner)})
	if err != nil {
		return err
	}
	_, err = m.git.Run(ctx, dir, "update-ref", "-m", "agentd: owner", RefOwner+branch, strings.TrimSpace(string(out)))
	return err
}

type wtEntry struct {
	path   string
	branch string // full ref, "" if detached
}

// worktrees lists registered worktrees; the first is the main one.
func (m *Manager) worktrees(ctx context.Context, dir string) ([]wtEntry, error) {
	out, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Args: []string{"worktree", "list", "--porcelain", "-z"}})
	if err != nil {
		return nil, err
	}
	var list []wtEntry
	for _, rec := range gitx.SplitZ(out) {
		switch {
		case strings.HasPrefix(rec, "worktree "):
			list = append(list, wtEntry{path: canon(strings.TrimPrefix(rec, "worktree "))})
		case strings.HasPrefix(rec, "branch ") && len(list) > 0:
			list[len(list)-1].branch = strings.TrimPrefix(rec, "branch ")
		}
	}
	return list, nil
}

// dropStale removes the registration of our own worktrees whose directory
// was deleted by hand, when they sit at dir or hold branchRef: otherwise the
// branch would stay "checked out" forever. A registration is dropped only if
// its .git file is gone, it is not locked and it carries our marker; the
// main worktree and everything else are left alone (no global prune). The
// remaining entries are returned.
func (m *Manager) dropStale(commonDir string, wts []wtEntry, dir, branchRef string) ([]wtEntry, error) {
	kept := make([]wtEntry, 0, len(wts))
	for i, w := range wts {
		if i == 0 || (w.path != dir && w.branch != branchRef) {
			kept = append(kept, w)
			continue
		}
		// Gone as git sees it: no .git file (the directory itself may have
		// been recreated empty).
		if _, err := os.Lstat(filepath.Join(w.path, ".git")); !errors.Is(err, fs.ErrNotExist) {
			kept = append(kept, w)
			continue
		}
		admin, err := adminDir(commonDir, w.path)
		if err != nil {
			return nil, err
		}
		if admin == "" || exists(filepath.Join(admin, "locked")) || !exists(filepath.Join(admin, MarkerFile)) {
			kept = append(kept, w)
			continue
		}
		if err := os.RemoveAll(admin); err != nil {
			return nil, err
		}
	}
	return kept, nil
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func isEmptyDir(p string) (exists, empty bool, err error) {
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, true, nil
	}
	return true, false, err
}

// Prepare creates (or adopts) the run's linked worktree.
func (m *Manager) Prepare(ctx context.Context, req PrepareRequest) (*Prepared, error) {
	res, err := m.prepare(ctx, req)
	return res, wrap("prepare", req.Dir, err)
}

func (m *Manager) prepare(ctx context.Context, req PrepareRequest) (*Prepared, error) {
	if req.Owner == "" {
		return nil, errors.New("owner is required")
	}
	if m.secretsErr != nil {
		return nil, m.secretsErr
	}
	r, err := m.openRepo(ctx, req.RepoPath)
	if err != nil {
		return nil, err
	}
	if err := m.checkBranchName(ctx, r.top, req.Branch); err != nil {
		return nil, err
	}
	dir, err := targetPath(req.Dir)
	if err != nil {
		return nil, err
	}
	if within(dir, r.top) || within(r.top, dir) || within(dir, r.commonDir) || within(dir, r.gitDir) {
		return nil, fmt.Errorf("%w: worktree %s overlaps the checkout %s", ErrUnsafePath, dir, r.top)
	}

	unlock, err := lockCommonDir(ctx, r.commonDir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	branchRef := "refs/heads/" + req.Branch
	head, err := m.resolve(ctx, r.top, branchRef)
	if err != nil {
		return nil, err
	}
	wts, err := m.worktrees(ctx, r.top)
	if err != nil {
		return nil, err
	}
	if wts, err = m.dropStale(r.commonDir, wts, dir, branchRef); err != nil {
		return nil, err
	}
	var atDir, holder *wtEntry
	for i := range wts {
		if wts[i].path == dir {
			atDir = &wts[i]
		}
		if wts[i].branch == branchRef {
			holder = &wts[i]
		}
	}

	res := &Prepared{RepoTop: r.top, CommonDir: r.commonDir, Dir: dir, Branch: req.Branch}

	if head != "" {
		owner, err := m.readOwner(ctx, r.top, req.Branch)
		if err != nil {
			return nil, err
		}
		baseline, err := m.resolve(ctx, r.top, RefLocalState+req.Branch)
		if err != nil {
			return nil, err
		}
		switch {
		case req.Continue && owner != req.Owner:
			return nil, fmt.Errorf("%w: branch %s is owned by %q", ErrOwnerMismatch, req.Branch, owner)
		case req.Continue:
			if baseline == "" {
				// Owned but baseline lost: the adoption point becomes the
				// baseline, so earlier work is not attributed to this run.
				baseline = head
				if _, err := m.git.Run(ctx, r.top, "update-ref", "-m", "agentd: baseline", RefLocalState+req.Branch, baseline); err != nil {
					return nil, err
				}
			}
			res.Adopted, res.Baseline, res.Head = true, baseline, head
			if atDir != nil && atDir.branch == branchRef {
				res.Reused = true
			} else {
				if atDir != nil {
					return nil, fmt.Errorf("%w: %s is a worktree of another branch", ErrDirInUse, dir)
				}
				if holder != nil {
					return nil, fmt.Errorf("%w: %s at %s", ErrBranchCheckedOut, req.Branch, holder.path)
				}
				if err := m.checkSubpath(ctx, r.top, head, req.Subpath); err != nil {
					return nil, err
				}
				if err := m.addWorktree(ctx, r.top, dir, req.Branch, req.Owner); err != nil {
					return nil, err
				}
			}
			return m.finishPrepare(res, req.Subpath)
		case owner == req.Owner && baseline == head && holder == nil:
			// Ours and without work (e.g. a previous attempt that died before
			// reporting the branch): safe to recreate below.
			if _, err := m.git.Run(ctx, r.top, "update-ref", "-d", branchRef, head); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("%w: %s", ErrBranchExists, req.Branch)
		}
	}

	if atDir != nil {
		return nil, fmt.Errorf("%w: %s is already a worktree", ErrDirInUse, dir)
	}
	if exists, empty, err := isEmptyDir(dir); err != nil {
		return nil, err
	} else if exists && !empty {
		return nil, fmt.Errorf("%w: %s is not empty", ErrDirInUse, dir)
	}

	var baseline string
	if req.FromBaseRef {
		if baseline, err = m.resolveBase(ctx, r.top, req.BaseRef); err != nil {
			return nil, err
		}
	} else {
		if baseline, err = m.snapshot(ctx, r); err != nil {
			return nil, err
		}
		res.Snapshot = baseline
	}

	if err := m.checkSubpath(ctx, r.top, baseline, req.Subpath); err != nil {
		return nil, err
	}

	// Pin the baseline first: from here on it survives the user's gc.
	if _, err := m.git.Run(ctx, r.top, "update-ref", "-m", "agentd: baseline", RefLocalState+req.Branch, baseline); err != nil {
		return nil, err
	}
	if err := m.writeOwner(ctx, r.top, req.Branch, req.Owner); err != nil {
		return nil, err
	}
	// Create the branch only if it does not exist (empty old value).
	if _, err := m.git.Run(ctx, r.top, "update-ref", "-m", "agentd: branch", branchRef, baseline, ""); err != nil {
		return nil, err
	}
	if err := m.addWorktree(ctx, r.top, dir, req.Branch, req.Owner); err != nil {
		// Roll back the branch; the hidden refs only pin objects.
		_, _ = m.git.Run(context.WithoutCancel(ctx), r.top, "update-ref", "-d", branchRef, baseline)
		return nil, err
	}
	res.Baseline, res.Head = baseline, baseline
	return m.finishPrepare(res, req.Subpath)
}

func (m *Manager) finishPrepare(res *Prepared, subpath string) (*Prepared, error) {
	wd, err := effectiveWorkdir(res.Dir, subpath)
	if err != nil {
		return nil, err
	}
	res.Workdir = wd
	return res, nil
}

func (m *Manager) addWorktree(ctx context.Context, top, dir, branch, owner string) error {
	_, err := m.git.Run(ctx, top, "worktree", "add", "--quiet", "--", dir, branch)
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "already checked out") || strings.Contains(msg, "already used by worktree") {
			return fmt.Errorf("%w: %w", ErrBranchCheckedOut, err)
		}
		return err
	}
	admin, err := m.git.Run(ctx, dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(admin, MarkerFile), []byte(owner+"\n"), 0o600)
}

// checkSubpath verifies, before anything is created, that subpath is a
// directory in commit.
func (m *Manager) checkSubpath(ctx context.Context, top, commit, subpath string) error {
	if subpath == "" || subpath == "." {
		return nil
	}
	if !filepath.IsLocal(subpath) {
		return fmt.Errorf("%w: %q", ErrBadSubpath, subpath)
	}
	rel := filepath.ToSlash(filepath.Clean(subpath))
	// "<commit>:<path>" takes the rest of the string as the path, so the
	// object type is checked separately.
	oid, err := m.git.Run(ctx, top, "rev-parse", "--verify", "--quiet", "--end-of-options", commit+":"+rel)
	if err != nil && gitx.ExitCode(err) != 1 {
		return err
	}
	if oid != "" && err == nil {
		typ, err := m.git.Run(ctx, top, "cat-file", "-t", oid)
		if err != nil {
			return err
		}
		if typ == "tree" {
			return nil
		}
	}
	return fmt.Errorf("%w: %q is not a directory at %s", ErrBadSubpath, subpath, commit)
}

// resolveBase resolves base_ref: as given, then as origin/<ref>. Local mode
// does not fetch, so a stale local copy of the ref is used as is.
func (m *Manager) resolveBase(ctx context.Context, top, ref string) (string, error) {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("%w: %q", ErrBaseRef, ref)
	}
	for _, cand := range []string{ref, "refs/remotes/origin/" + ref} {
		c, err := m.resolve(ctx, top, cand)
		if err != nil {
			return "", err
		}
		if c != "" {
			return c, nil
		}
	}
	return "", fmt.Errorf("%w: %q", ErrBaseRef, ref)
}

// copyIndex copies the index at src to dst preserving its mtime (lesson 16:
// a fresh mtime makes racily-clean entries look clean, hiding same-size
// modifications). A missing src leaves dst absent (empty index).
func copyIndex(src, dst string) error {
	in, err := os.Open(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, st.ModTime(), st.ModTime())
}

// privateTree stages the whole working tree of top into a private copy of
// index and returns the tree and the private index path (inside tmp).
func (m *Manager) privateTree(ctx context.Context, top, index, tmp string, check bool, pathspec []string) (tree string, env []string, err error) {
	priv := filepath.Join(tmp, "index")
	if err := copyIndex(index, priv); err != nil {
		return "", nil, err
	}
	env = []string{"GIT_INDEX_FILE=" + priv}
	if check {
		if err := m.checkUntracked(ctx, top, env); err != nil {
			return "", nil, err
		}
	}
	args := append([]string{"-c", "core.splitIndex=false", "add", "-A", "--"}, pathspec...)
	if _, err := m.git.Exec(ctx, gitx.Cmd{Dir: top, Env: env, Args: args}); err != nil {
		return "", nil, err
	}
	out, err := m.git.Exec(ctx, gitx.Cmd{Dir: top, Env: env, Args: []string{"write-tree"}})
	if err != nil {
		return "", nil, err
	}
	return strings.TrimSpace(string(out)), env, nil
}

// checkUntracked refuses a snapshot whose untracked, non-ignored files
// include secrets (all of them are listed), a symlink, or exceed the limits.
// It runs before "git add", so nothing of a refused file is ever hashed into
// the user's object store.
func (m *Manager) checkUntracked(ctx context.Context, top string, env []string) error {
	out, err := m.git.Exec(ctx, gitx.Cmd{Dir: top, Env: env,
		Args: []string{"ls-files", "-z", "--others", "--exclude-standard"}})
	if err != nil {
		return err
	}
	names := gitx.SplitZ(out)
	if secrets := m.secrets.filter(names); len(secrets) > 0 {
		return &SecretError{Paths: secrets}
	}
	lim := &LimitError{MaxFiles: m.maxFiles, MaxBytes: m.maxBytes}
	for _, name := range names {
		lim.Files++
		fi, err := os.Lstat(filepath.Join(top, strings.TrimSuffix(name, "/")))
		if err != nil {
			continue // vanished meanwhile
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			lim.Symlink = name
			return lim
		}
		if fi.Mode().IsRegular() {
			lim.Bytes += fi.Size()
		}
		if lim.Files > lim.MaxFiles || lim.Bytes > lim.MaxBytes {
			return lim
		}
	}
	return nil
}

func (m *Manager) commitTree(ctx context.Context, dir, tree, parent, msg string) (string, error) {
	args := []string{"commit-tree", tree, "-m", msg}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	out, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Env: m.identityEnv(), Args: args})
	return strings.TrimSpace(string(out)), err
}

// snapshot records the developer's current state (staged, unstaged and
// untracked, minus ignored files) as a commit whose parent is their HEAD.
// It returns HEAD itself when the state is clean.
func (m *Manager) snapshot(ctx context.Context, r repoInfo) (string, error) {
	head, err := m.resolve(ctx, r.top, "HEAD")
	if err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp("", "agentd-snap-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	tree, _, err := m.privateTree(ctx, r.top, r.index, tmp, true, nil)
	if err != nil {
		return "", err
	}
	if head != "" {
		headTree, err := m.git.Run(ctx, r.top, "rev-parse", "--verify", head+"^{tree}")
		if err != nil {
			return "", err
		}
		if headTree == tree {
			return head, nil
		}
	}
	return m.commitTree(ctx, r.top, tree, head, "agentd: local state snapshot")
}

// FinalizeRequest describes the end of a run (success, failure or cancel).
type FinalizeRequest struct {
	Dir    string // worktree root returned by Prepare
	Branch string
	// AutoCommit commits uncommitted changes on the branch; otherwise they
	// are stored under RefLeftovers+Branch+"/"+LeftoversKey. Even with
	// AutoCommit, new files matching the secret denylist and changes over the
	// limits (Config.MaxUntrackedFiles/Bytes) go to the leftovers ref.
	AutoCommit bool
	Message    string // auto-commit message; default "agentd: uncommitted changes"
	// LeftoversKey names the leftovers ref (e.g. the run id); default a UTC
	// timestamp.
	LeftoversKey string
	// Exclude lists worktree-relative paths never committed (e.g. files
	// written by the brief injector that are not tracked by the repo).
	Exclude []string
}

// Result is what to report in the `branch` field of complete/fail/cancel-ack.
type Result struct {
	Dir      string
	Branch   string
	Head     string // branch head after finalize ("" if the branch vanished)
	Baseline string // "" if the baseline ref is missing
	HasWork  bool   // Head differs from Baseline
	// AutoCommit is the commit created for uncommitted changes, if any.
	AutoCommit string
	// LeftoversRef/Leftovers hold uncommitted changes not committed on the
	// branch (AutoCommit off, HEAD no longer on the branch, secrets, or
	// changes over the limits). With an AutoCommit, the leftovers commit is
	// its child and holds just the secrets.
	LeftoversRef string
	Leftovers    string
	// Secrets lists the new files (worktree-relative) matching the secret
	// denylist: never committed on the branch, only in the leftovers ref.
	Secrets []string
	// OverLimit is set when AutoCommit was asked but the uncommitted changes
	// exceed the limits: nothing was auto-committed, everything is in the
	// leftovers ref. OverLimitReason says why.
	OverLimit       bool
	OverLimitReason string
	// HeadOnBranch is false if the agent switched or detached HEAD.
	HeadOnBranch bool
	// BaselineLost is set when Head does not contain Baseline: the branch was
	// reset, rebased or squashed away from it, so it must not be delivered
	// as work (see the package doc). BaselineLostRef pins Head.
	BaselineLost    bool
	BaselineLostRef string
}

// Deliverable reports whether the branch can be reported as the run's work:
// it moved past the baseline and still contains it.
func (r *Result) Deliverable() bool {
	return r != nil && r.HasWork && !r.BaselineLost
}

// BaselineErr returns an error matching ErrBaselineLost (and ErrWorkspace)
// when the baseline was lost, nil otherwise.
func (r *Result) BaselineErr() error {
	if r == nil || !r.BaselineLost {
		return nil
	}
	return BaselineLostError(r.Branch, r.Baseline, r.Head, r.BaselineLostRef)
}

// BaselineLostError describes a branch rewritten away from its baseline.
func BaselineLostError(branch, baseline, head, ref string) error {
	return fmt.Errorf("%w: branch %s (head %s) was rewritten and no longer contains the starting state %s; "+
		"delivering it would revert the developer's changes captured at the start. The head is saved in %s",
		ErrBaselineLost, branch, head, baseline, ref)
}

// Finalize preserves the agent's uncommitted work. It never removes the
// worktree; on error the returned message includes its path.
func (m *Manager) Finalize(ctx context.Context, req FinalizeRequest) (*Result, error) {
	res, err := m.finalize(ctx, req)
	return res, wrap("finalize", req.Dir, err)
}

// FinalizeTimeout bounds Finalize, which ignores the caller's cancellation:
// it runs on every exit, cancellation included.
const FinalizeTimeout = 2 * time.Minute

// MarkerFile is written in the git admin directory of every worktree we
// create (<common>/worktrees/<id>/); Remove refuses worktrees without it.
const MarkerFile = "agentd-owner"

func (m *Manager) finalize(ctx context.Context, req FinalizeRequest) (*Result, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), FinalizeTimeout)
	defer cancel()
	dir, err := filepath.EvalSymlinks(req.Dir)
	if err != nil {
		return nil, err
	}
	r, err := m.inspect(ctx, dir)
	if err != nil {
		return nil, err
	}
	if r.top != dir {
		return nil, fmt.Errorf("%w: %s is not a worktree root", ErrNotLinkedWorktree, dir)
	}
	if err := m.checkBranchName(ctx, dir, req.Branch); err != nil {
		return nil, err
	}
	unlock, err := lockCommonDir(ctx, r.commonDir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	branchRef := "refs/heads/" + req.Branch
	res := &Result{Dir: dir, Branch: req.Branch}
	if res.Baseline, err = m.resolve(ctx, dir, RefLocalState+req.Branch); err != nil {
		return nil, err
	}
	sym, _ := m.git.Run(ctx, dir, "symbolic-ref", "--quiet", "HEAD")
	res.HeadOnBranch = sym == branchRef
	head, err := m.resolve(ctx, dir, "HEAD")
	if err != nil {
		return nil, err
	}

	var idxErr error
	if head != "" {
		tmp, err := os.MkdirTemp("", "agentd-fin-")
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		pathspec := []string{":/"}
		for _, p := range req.Exclude {
			pathspec = append(pathspec, ":(top,exclude,literal)"+filepath.ToSlash(filepath.Clean(p)))
		}
		tree, env, err := m.privateTree(ctx, dir, r.index, tmp, false, pathspec)
		if err != nil {
			return nil, err
		}
		headTree, err := m.git.Run(ctx, dir, "rev-parse", "--verify", head+"^{tree}")
		if err != nil {
			return nil, err
		}
		if tree != headTree {
			changes, err := m.changes(ctx, dir, headTree, tree)
			if err != nil {
				return nil, err
			}
			// Secrets: files new to HEAD (untracked, or staged by the agent)
			// matching the denylist. Files tracked at HEAD are not checked.
			var kept []change
			for _, c := range changes {
				if c.status == 'A' && m.secrets.match(c.path) {
					res.Secrets = append(res.Secrets, c.path)
				} else {
					kept = append(kept, c)
				}
			}
			auto := req.AutoCommit && res.HeadOnBranch
			if auto {
				reason, err := m.overLimit(ctx, dir, kept)
				if err != nil {
					return nil, err
				}
				if reason != "" {
					res.OverLimit, res.OverLimitReason, auto = true, reason, false
				}
			}
			parent := head
			if auto {
				commitTree := tree
				if len(res.Secrets) > 0 {
					if commitTree, err = m.dropFromIndex(ctx, dir, env, res.Secrets, len(head)); err != nil {
						return nil, err
					}
				}
				if commitTree != headTree {
					msg := req.Message
					if msg == "" {
						msg = "agentd: uncommitted changes"
					}
					c, err := m.commitTree(ctx, dir, commitTree, head, msg)
					if err != nil {
						return nil, err
					}
					if _, err := m.git.Run(ctx, dir, "update-ref", "-m", "agentd: auto-commit", branchRef, c, head); err != nil {
						return nil, err
					}
					res.AutoCommit, parent = c, c
					// The private index matches the new HEAD (and keeps the
					// skip-worktree bits): install it so status is clean. The
					// commit is already safe, so a failure here is reported
					// together with the result.
					if err := installIndex(filepath.Join(tmp, "index"), r.index); err != nil {
						idxErr = fmt.Errorf("auto-commit %s done, but the worktree index was not updated: %w", c, err)
					}
				}
			}
			if !auto || len(res.Secrets) > 0 {
				// The full tree, secrets included: the leftovers ref is local.
				if err := m.saveLeftovers(ctx, dir, req, tree, parent, res); err != nil {
					return nil, err
				}
			}
		}
	}

	if res.Head, err = m.resolve(ctx, dir, branchRef); err != nil {
		return nil, err
	}
	res.HasWork = res.Head != "" && res.Head != res.Baseline
	if res.HasWork && res.Baseline != "" {
		if err := m.checkBaseline(ctx, dir, req, res); err != nil {
			return res, errors.Join(idxErr, err)
		}
	}
	return res, idxErr
}

// checkBaseline sets BaselineLost when the branch head no longer contains
// the baseline, and pins the head under a leftovers ref of its own (the
// uncommitted-work leftovers ref is never overwritten).
func (m *Manager) checkBaseline(ctx context.Context, dir string, req FinalizeRequest, res *Result) error {
	_, err := m.git.Run(ctx, dir, "merge-base", "--is-ancestor", res.Baseline, res.Head)
	if err == nil {
		return nil
	}
	if gitx.ExitCode(err) != 1 {
		return err
	}
	res.BaselineLost = true
	key := req.LeftoversKey
	if key == "" {
		key = time.Now().UTC().Format("20060102T150405.000Z")
	}
	ref := RefLeftovers + req.Branch + "/" + key + "-baseline-lost"
	if _, err := m.git.Run(ctx, dir, "check-ref-format", ref); err != nil {
		return fmt.Errorf("invalid leftovers key %q", key)
	}
	if _, err := m.git.Run(ctx, dir, "update-ref", "-m", "agentd: baseline lost", ref, res.Head); err != nil {
		return err
	}
	res.BaselineLostRef = ref
	return nil
}

// saveLeftovers stores tree as a child of parent under the leftovers ref.
func (m *Manager) saveLeftovers(ctx context.Context, dir string, req FinalizeRequest, tree, parent string, res *Result) error {
	c, err := m.commitTree(ctx, dir, tree, parent, "agentd: leftovers")
	if err != nil {
		return err
	}
	key := req.LeftoversKey
	if key == "" {
		key = time.Now().UTC().Format("20060102T150405.000Z")
	}
	ref := RefLeftovers + req.Branch + "/" + key
	if _, err := m.git.Run(ctx, dir, "check-ref-format", ref); err != nil {
		return fmt.Errorf("invalid leftovers key %q", key)
	}
	if _, err := m.git.Run(ctx, dir, "update-ref", "-m", "agentd: leftovers", ref, c); err != nil {
		return err
	}
	res.LeftoversRef, res.Leftovers = ref, c
	return nil
}

// change is one entry of a tree diff.
type change struct {
	status byte // A, M, T, D
	mode   string
	oid    string // new blob ("" for D)
	path   string
}

// changes lists what differs between two trees (no rename detection).
func (m *Manager) changes(ctx context.Context, dir, from, to string) ([]change, error) {
	out, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Args: []string{"diff-tree", "-r", "-z", "--no-renames", "--raw", from, to}})
	if err != nil {
		return nil, err
	}
	f := gitx.SplitZ(out)
	var list []change
	for i := 0; i+1 < len(f); i += 2 {
		// ":<old mode> <new mode> <old oid> <new oid> <status>"
		meta := strings.Fields(strings.TrimPrefix(f[i], ":"))
		if len(meta) != 5 || meta[4] == "" {
			return nil, fmt.Errorf("unexpected diff-tree record %q", f[i])
		}
		c := change{status: meta[4][0], mode: meta[1], path: f[i+1]}
		if c.status != 'D' {
			c.oid = meta[3]
		}
		list = append(list, c)
	}
	return list, nil
}

// overLimit applies the snapshot limits to the changes finalize would
// auto-commit: files added or modified, and their size. Deletions do not
// count. It returns "" when within the limits.
func (m *Manager) overLimit(ctx context.Context, dir string, changes []change) (string, error) {
	var files int
	var oids bytes.Buffer
	for _, c := range changes {
		if c.status == 'D' {
			continue
		}
		files++
		if c.mode != "160000" { // a submodule commit has no size here
			oids.WriteString(c.oid + "\n")
		}
	}
	var size int64
	if oids.Len() > 0 {
		out, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Args: []string{"cat-file", "--batch-check=%(objectsize)"}, Stdin: oids.Bytes()})
		if err != nil {
			return "", err
		}
		for _, line := range strings.Fields(string(out)) {
			n, err := strconv.ParseInt(line, 10, 64)
			if err != nil {
				continue // "missing"
			}
			size += n
		}
	}
	if files > m.maxFiles || size > m.maxBytes {
		return fmt.Sprintf("uncommitted changes exceed the auto-commit limits: %d files, %d bytes (max %d files, %d bytes)",
			files, size, m.maxFiles, m.maxBytes), nil
	}
	return "", nil
}

// dropFromIndex removes paths from the private index (env) and returns the
// resulting tree.
func (m *Manager) dropFromIndex(ctx context.Context, dir string, env, paths []string, oidLen int) (string, error) {
	var info bytes.Buffer
	zero := strings.Repeat("0", oidLen)
	for _, p := range paths {
		fmt.Fprintf(&info, "0 %s\t%s\x00", zero, p)
	}
	if _, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Env: env, Args: []string{"update-index", "-z", "--index-info"}, Stdin: info.Bytes()}); err != nil {
		return "", err
	}
	out, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Env: env, Args: []string{"write-tree"}})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// installIndex replaces the worktree index through index.lock, as git does.
// An existing index.lock (someone else is writing) is an error.
func installIndex(src, dst string) error {
	lock := dst + ".lock"
	if err := copyIndex(src, lock); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			_ = os.Remove(lock)
		}
		return err
	}
	if err := os.Rename(lock, dst); err != nil {
		_ = os.Remove(lock)
		return err
	}
	return nil
}

// Remove deletes a run worktree registered in the repository at repoPath and
// its registration. It refuses the main worktree and any directory that is
// not a linked worktree of that repository; it never deletes anything else.
// A registered worktree whose directory is already gone only loses its
// registration. Removing an unknown, missing directory is a no-op.
func (m *Manager) Remove(ctx context.Context, repoPath, dir string) error {
	return wrap("remove", dir, m.remove(ctx, repoPath, dir))
}

func (m *Manager) remove(ctx context.Context, repoPath, dir string) error {
	r, err := m.openRepo(ctx, repoPath)
	if err != nil {
		return err
	}
	target, err := targetPath(dir)
	if err != nil {
		return err
	}
	if within(r.top, target) || within(target, r.top) {
		return fmt.Errorf("%w: %s overlaps the checkout %s", ErrNotLinkedWorktree, target, r.top)
	}
	unlock, err := lockCommonDir(ctx, r.commonDir)
	if err != nil {
		return err
	}
	defer unlock()

	wts, err := m.worktrees(ctx, r.top)
	if err != nil {
		return err
	}
	_, statErr := os.Lstat(target)
	exists := statErr == nil
	for i, w := range wts {
		if w.path != target {
			continue
		}
		if i == 0 {
			return fmt.Errorf("%w: %s is the main worktree", ErrNotLinkedWorktree, target)
		}
		admin, err := adminDir(r.commonDir, target)
		if err != nil {
			return err
		}
		if admin == "" {
			return fmt.Errorf("%w: no registration found for %s", ErrNotLinkedWorktree, target)
		}
		if _, err := os.Stat(filepath.Join(admin, MarkerFile)); err != nil {
			// The user's own linked worktree: never ours to delete.
			return fmt.Errorf("%w: %s was not created by agentd", ErrNotLinkedWorktree, target)
		}
		if exists {
			_, err := m.git.Run(ctx, r.top, "worktree", "remove", "--force", "--force", "--", target)
			return err
		}
		// Already deleted: drop only its registration, without pruning the
		// user's other stale worktrees.
		return os.RemoveAll(admin)
	}
	if exists {
		return fmt.Errorf("%w: %s is not registered in %s", ErrNotLinkedWorktree, target, r.top)
	}
	return nil
}

// adminDir finds <common>/worktrees/<id> whose gitdir points into target
// ("" if none).
func adminDir(commonDir, target string) (string, error) {
	base := filepath.Join(commonDir, "worktrees")
	ents, err := os.ReadDir(base)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(base, e.Name(), "gitdir"))
		if err != nil {
			continue
		}
		if canon(filepath.Dir(strings.TrimSpace(string(b)))) == target {
			return filepath.Join(base, e.Name()), nil
		}
	}
	return "", nil
}

// ReleaseBranch deletes the hidden baseline and owner refs of a branch (GC,
// after the subject is done). The branch and its leftovers are kept: they are
// the user's work.
func (m *Manager) ReleaseBranch(ctx context.Context, repoPath, branch string) error {
	return wrap("release", repoPath, m.release(ctx, repoPath, branch))
}

func (m *Manager) release(ctx context.Context, repoPath, branch string) error {
	r, err := m.openRepo(ctx, repoPath)
	if err != nil {
		return err
	}
	if err := m.checkBranchName(ctx, r.top, branch); err != nil {
		return err
	}
	unlock, err := lockCommonDir(ctx, r.commonDir)
	if err != nil {
		return err
	}
	defer unlock()
	for _, ref := range []string{RefLocalState + branch, RefOwner + branch} {
		if _, err := m.git.Run(ctx, r.top, "update-ref", "-d", ref); err != nil {
			return err
		}
	}
	return nil
}
