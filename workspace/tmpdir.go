//go:build unix

package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/dursofabio/agent-daemon/workspace/layout"
)

// Each run gets a private temporary directory (TMPDIR, TMP, TEMP) under a
// short base, so the agent's tools can bind Unix sockets in it (lesson 20),
// and nothing it leaves there outlives the run.
//
// The directory is named after its run folder (tempPrefix) plus a random
// suffix. Removal is driven by the name, not by a recorded path: it runs only
// while holding the folder's lock (Finalize, failed Prepare, Startup, GC,
// recycling), picks only directories carrying that folder's prefix, owned by
// this user and not symlinks, so a crash before anything was recorded leaves
// nothing behind and another live run's directory is never touched.

// tempPrefix ties a temporary directory to its run folder.
func tempPrefix(dir layout.RunDir) string {
	h := sha256.Sum256([]byte(dir.Path))
	return "agentd-" + hex.EncodeToString(h[:6]) + "-"
}

// makeTempDir creates the run's temporary directory (mode 0700).
func (m *Manager) makeTempDir(dir layout.RunDir) (string, error) {
	return os.MkdirTemp(m.tempRoot, tempPrefix(dir))
}

// removeTempDirs deletes the temporary directories of a run folder. The
// caller holds the folder's lock.
func (m *Manager) removeTempDirs(dir layout.RunDir) error {
	des, err := os.ReadDir(m.tempRoot)
	if err != nil {
		return err
	}
	prefix := tempPrefix(dir)
	uid := uint32(os.Getuid())
	var errs []error
	for _, de := range des {
		if !strings.HasPrefix(de.Name(), prefix) {
			continue
		}
		p := filepath.Join(m.tempRoot, de.Name())
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() { // a symlink is not a directory here
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != uid {
			continue
		}
		if err := forceRemoveAll(p); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// forceRemoveAll is os.RemoveAll that also copes with directories the
// agent's tools made read-only. It never follows symlinks.
func forceRemoveAll(p string) error {
	if err := os.RemoveAll(p); err == nil {
		return nil
	}
	_ = filepath.WalkDir(p, func(q string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(q, 0o700)
		}
		return nil
	})
	return os.RemoveAll(p)
}
