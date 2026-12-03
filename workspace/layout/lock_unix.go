//go:build unix

package layout

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Lock is a held flock on a run folder's .task_lock.
type Lock struct {
	dir RunDir
	f   *os.File
}

// TryLock takes the flock on .task_lock without waiting, creating the file if
// needed. ErrBusy if it is held, by another process or by another descriptor
// of this one (flock belongs to the open file description).
func TryLock(d RunDir) (*Lock, error) {
	f, err := os.OpenFile(d.LockFile(), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("layout: %w", err)
	}
	if err := flockNB(f); err != nil {
		f.Close()
		return nil, err
	}
	return &Lock{dir: d, f: f}, nil
}

// isCurrent reports whether the locked file is still the one at the path.
func (k *Lock) isCurrent() bool {
	held, err := k.f.Stat()
	if err != nil {
		return false
	}
	now, err := os.Lstat(k.dir.LockFile())
	return err == nil && os.SameFile(held, now)
}

// Unlock drops the lock. Safe to call twice.
func (k *Lock) Unlock() {
	if k == nil || k.f == nil {
		return
	}
	_ = syscall.Flock(int(k.f.Fd()), syscall.LOCK_UN)
	k.f.Close()
	k.f = nil
}

// Probe answers "is the owner alive?" without creating anything and without
// disturbing a live owner.
func Probe(d RunDir) (Liveness, error) {
	f, err := os.Open(d.LockFile())
	if errors.Is(err, fs.ErrNotExist) {
		return NoLock, nil
	}
	if err != nil {
		return NoLock, fmt.Errorf("layout: %w", err)
	}
	defer f.Close()
	if err := flockNB(f); err != nil {
		if errors.Is(err, ErrBusy) {
			return Alive, nil
		}
		return NoLock, err
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return Dead, nil
}

func flockNB(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			return ErrBusy
		default:
			return fmt.Errorf("layout: flock %s: %w", f.Name(), err)
		}
	}
}

// lockIndex serializes changes to the index across processes. The critical
// sections are short, so it waits.
func (l *Layout) lockIndex() (func(), error) {
	f, err := os.OpenFile(filepath.Join(l.root, indexName, ".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("layout: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("layout: lock index: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
