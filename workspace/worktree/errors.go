//go:build unix

package worktree

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrWorkspace is matched (errors.Is) by every error this package returns,
// except context cancellation. It maps to failure_reason workspace_error.
var ErrWorkspace = errors.New("workspace error")

// kind is a sentinel that also matches ErrWorkspace.
type kind struct{ msg string }

func (k *kind) Error() string { return k.msg }
func (k *kind) Unwrap() error { return ErrWorkspace }

var (
	// ErrUnsafePath: the path is (or resolves to) /, $HOME, an ancestor of
	// $HOME, or a system directory; or a worktree target overlaps the user's
	// checkout.
	ErrUnsafePath error = &kind{"unsafe path"}
	// ErrNotRepo: the path is not inside a non-bare git working tree.
	ErrNotRepo error = &kind{"not a git working tree"}
	// ErrSnapshotLimit: the developer's untracked files exceed the snapshot
	// limits or include a symlink. The concrete error is a *LimitError.
	ErrSnapshotLimit error = &kind{"snapshot limit exceeded"}
	// ErrSnapshotSecret: untracked, non-ignored files of the developer match
	// the secret denylist (Config.SecretPatterns). The concrete error is a
	// *SecretError.
	ErrSnapshotSecret error = &kind{"snapshot would capture secrets"}
	// ErrBadBranch: branch name rejected by git check-ref-format.
	ErrBadBranch error = &kind{"invalid branch name"}
	// ErrBranchExists: branch.continue is false and the branch already exists
	// with work on it (or is not ours).
	ErrBranchExists error = &kind{"branch already exists"}
	// ErrOwnerMismatch: branch.continue is true but the branch's registered
	// owner differs from the caller (or the branch has no registered owner).
	ErrOwnerMismatch error = &kind{"branch owner mismatch"}
	// ErrBranchCheckedOut: the branch is checked out in another worktree.
	ErrBranchCheckedOut error = &kind{"branch checked out in another worktree"}
	// ErrDirInUse: the target directory exists, is not empty, and is not a
	// reusable worktree of this branch.
	ErrDirInUse error = &kind{"worktree directory in use"}
	// ErrBadSubpath: subpath is absolute, escapes the worktree, or does not
	// exist as a directory.
	ErrBadSubpath error = &kind{"invalid subpath"}
	// ErrBaseRef: base_ref does not resolve to a commit.
	ErrBaseRef error = &kind{"base ref not found"}
	// ErrBaselineLost: the branch no longer contains its baseline (the agent
	// reset, rebased or squashed it away from the snapshot of the developer's
	// state). Finalize does not return it: it sets Result.BaselineLost, and
	// the caller decides (see the package doc).
	ErrBaselineLost error = &kind{"branch no longer contains its baseline"}
	// ErrNotLinkedWorktree: Remove was asked to delete something that is not
	// a linked worktree of the repository.
	ErrNotLinkedWorktree error = &kind{"not a linked worktree"}
)

// Error wraps a failure with the operation and the path it concerns. Its
// message always includes Path, so a failed finalize tells the user where the
// kept worktree is.
type Error struct {
	Op   string
	Path string
	Err  error
}

func (e *Error) Error() string {
	return fmt.Sprintf("workspace %s %s: %v", e.Op, e.Path, e.Err)
}

func (e *Error) Unwrap() []error {
	if errors.Is(e.Err, context.Canceled) || errors.Is(e.Err, context.DeadlineExceeded) {
		return []error{e.Err}
	}
	return []error{e.Err, ErrWorkspace}
}

func wrap(op, path string, err error) error {
	if err == nil {
		return nil
	}
	return &Error{Op: op, Path: path, Err: err}
}

// LimitError details why a snapshot was refused.
type LimitError struct {
	Files    int    // untracked files seen (may stop counting early)
	Bytes    int64  // their total size
	Symlink  string // first untracked symlink, if that is the reason
	MaxFiles int
	MaxBytes int64
}

func (e *LimitError) Error() string {
	if e.Symlink != "" {
		return fmt.Sprintf("untracked symlink %q is not allowed in a snapshot", e.Symlink)
	}
	return fmt.Sprintf("untracked files exceed snapshot limits: %d files, %d bytes (max %d files, %d bytes)",
		e.Files, e.Bytes, e.MaxFiles, e.MaxBytes)
}

func (e *LimitError) Unwrap() error { return ErrSnapshotLimit }

// SecretError lists the developer's untracked files that look like secrets
// and stopped the snapshot. Nothing was copied.
type SecretError struct {
	Paths []string // repository-relative, slash-separated
}

// maxListed bounds the paths spelled out in an error message.
const maxListed = 10

func (e *SecretError) Error() string {
	list := e.Paths
	more := ""
	if len(list) > maxListed {
		list, more = list[:maxListed], fmt.Sprintf(" and %d more", len(e.Paths)-maxListed)
	}
	return fmt.Sprintf("untracked files look like secrets and are not copied into the agent's worktree: %s%s; "+
		"add them to .gitignore or remove them", strings.Join(list, ", "), more)
}

func (e *SecretError) Unwrap() error { return ErrSnapshotSecret }
