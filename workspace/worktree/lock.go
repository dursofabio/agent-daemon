//go:build unix

package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// LockFileName is the lock file created inside the git common directory. Every
// mutation of a repository (snapshot refs, branches, worktree registrations)
// holds an exclusive flock on it, across processes.
const LockFileName = "agentd.lock"

// lockCommonDir takes the cross-process lock of a repository, waiting until
// ctx is done. flock locks belong to the open file description, so two calls
// in the same process also exclude each other.
func lockCommonDir(ctx context.Context, commonDir string) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(commonDir, LockFileName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
