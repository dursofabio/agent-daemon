//go:build unix

package worktree

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// deniedExact are directories that may never be a repository or a worktree
// target themselves (their subdirectories may be).
var deniedExact = []string{
	"/", "/Users", "/home", "/root", "/tmp", "/var", "/var/tmp", "/private",
	"/private/tmp", "/private/var", "/private/var/tmp", "/Volumes", "/opt",
	"/usr/local", "/mnt", "/media", "/srv", "/run", "/nix", "/snap",
}

// deniedTree are system directories denied together with everything below.
var deniedTree = []string{
	"/System", "/Library", "/Applications", "/bin", "/sbin", "/etc",
	"/private/etc", "/dev", "/proc", "/sys", "/boot", "/lib", "/lib32",
	"/lib64", "/libx32", "/cores", "/usr/bin", "/usr/sbin", "/usr/lib",
	"/usr/libexec", "/usr/share", "/usr/include", "/private/var/db",
	"/var/lib", "/var/log", "/var/run", "/var/db",
}

// underUsr: /usr is denied as a tree except for /usr/local/<x>.
func underUsr(p string) bool {
	return (p == "/usr" || strings.HasPrefix(p, "/usr/")) &&
		!strings.HasPrefix(p, "/usr/local/")
}

// canon resolves symlinks when the path exists. For a missing path it
// resolves the nearest existing ancestor and appends the rest, so a deleted
// worktree still compares equal to its canonical target (/var is
// /private/var on macOS).
func canon(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	dir, tail := p, ""
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			return p
		}
		tail = filepath.Join(filepath.Base(dir), tail)
		dir = parent
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(r, tail)
		}
	}
}

func within(p, dir string) bool {
	if dir == "/" {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

// checkDenied reports why p (already absolute and clean) is unsafe.
func checkDenied(p string) error {
	home := ""
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		home = canon(h)
	}
	if home != "" && within(home, p) {
		return fmt.Errorf("%w: %s is the home directory or one of its ancestors", ErrUnsafePath, p)
	}
	for _, d := range deniedExact {
		if p == d || p == canon(d) {
			return fmt.Errorf("%w: %s", ErrUnsafePath, p)
		}
	}
	for _, d := range deniedTree {
		if within(p, d) || within(p, canon(d)) {
			return fmt.Errorf("%w: %s is a system directory", ErrUnsafePath, p)
		}
	}
	if underUsr(p) {
		return fmt.Errorf("%w: %s is a system directory", ErrUnsafePath, p)
	}
	return nil
}

// ValidatePath checks a local repository path from the daemon configuration
// (ARP §12.7, architecture §4) and returns it canonicalized. The path must be
// absolute and an existing directory; it is rejected if, before or after
// resolving symlinks, it is /, $HOME or one of its ancestors, or a system
// directory. Comparisons use canonical paths (lesson 19: /tmp is /private/tmp
// on macOS).
func ValidatePath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: %q is not absolute", ErrUnsafePath, path)
	}
	clean := filepath.Clean(path)
	if err := checkDenied(clean); err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	if err := checkDenied(real); err != nil {
		return "", err
	}
	st, err := os.Stat(real)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%w: %s is not a directory", ErrUnsafePath, real)
	}
	return real, nil
}

// targetPath canonicalizes a worktree target that may not exist yet: its
// parent must exist.
func targetPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: %q is not absolute", ErrUnsafePath, path)
	}
	clean := filepath.Clean(path)
	if err := checkDenied(clean); err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(clean))
	if err != nil {
		return "", fmt.Errorf("%w: parent of %s: %w", ErrUnsafePath, clean, err)
	}
	real := filepath.Join(parent, filepath.Base(clean))
	if fi, err := os.Lstat(real); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: %s is a symlink", ErrUnsafePath, real)
	}
	if err := checkDenied(real); err != nil {
		return "", err
	}
	return real, nil
}

// effectiveWorkdir resolves subpath inside the worktree root wt.
func effectiveWorkdir(wt, subpath string) (string, error) {
	if subpath == "" || subpath == "." {
		return wt, nil
	}
	if !filepath.IsLocal(subpath) {
		return "", fmt.Errorf("%w: %q", ErrBadSubpath, subpath)
	}
	p, err := filepath.EvalSymlinks(filepath.Join(wt, subpath))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%w: %q does not exist in the worktree", ErrBadSubpath, subpath)
		}
		return "", fmt.Errorf("%w: %w", ErrBadSubpath, err)
	}
	if !within(p, wt) {
		return "", fmt.Errorf("%w: %q escapes the worktree", ErrBadSubpath, subpath)
	}
	st, err := os.Stat(p)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("%w: %q is not a directory", ErrBadSubpath, subpath)
	}
	return p, nil
}
