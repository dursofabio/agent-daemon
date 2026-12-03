package layout

import (
	"fmt"
	"os"
	"path/filepath"
)

// MaxSocketPath is the longest usable Unix socket path: sun_path is 104 bytes
// on macOS (108 on Linux) including the terminating NUL (lesson 20).
const MaxSocketPath = 103

// ShortTempDir creates a private (0700) temporary directory under /tmp, not
// under os.TempDir(): on macOS $TMPDIR is a long /var/folders/... path that
// leaves no room for socket names (lesson 20). The path is canonical
// (/private/tmp on macOS, lesson 19). The caller removes it.
func ShortTempDir(prefix string) (string, error) {
	base, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		base = os.TempDir()
	}
	dir, err := os.MkdirTemp(base, Sanitize(prefix)+"-")
	if err != nil {
		return "", fmt.Errorf("layout: %w", err)
	}
	return dir, nil
}

// SocketPath joins dir and name and fails if the result is too long to bind.
func SocketPath(dir, name string) (string, error) {
	p := filepath.Join(dir, name)
	if len(p) > MaxSocketPath {
		return "", fmt.Errorf("layout: socket path %q is %d bytes, max %d", p, len(p), MaxSocketPath)
	}
	return p, nil
}
