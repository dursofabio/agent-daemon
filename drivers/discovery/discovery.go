//go:build unix

// Package discovery finds the coding-agent CLIs on the developer's machine
// and checks that they can run.
//
// Resolution order for a command name (Resolver.Find):
//  1. an explicit override: Query.Override, then the environment variable
//     Query.EnvVar (default AGENTD_<NAME>_PATH). An invalid override is an
//     error, never a silent fallback;
//  2. the daemon's own PATH;
//  3. the user's login shell, `$SHELL -ilc` (lesson 4: a daemon started by
//     launchd or a GUI lacks the PATH that version managers set up in the
//     rc files). The script neutralizes an alias or function with the same
//     name, prints the answer between unique markers (rc files may print
//     anything) and runs under a timeout that kills the whole process group.
//
// Only an absolute path to an executable regular file is accepted; its
// directory is canonicalized (symlinks resolved) and the result checked
// again. Results of steps 2 and 3 are cached for TTL, keyed on (name, PATH,
// SHELL, HOME), and re-resolved as soon as the cached file disappears (the
// CLI was updated or moved). After the TTL, if the login shell fails (rather
// than answering that the command is unknown), the expired path is still
// returned while it exists.
//
// The login shell must understand `-ilc`, `command -v` and printf: any POSIX
// shell does. Other shells are best effort.
//
// Version probing and runtime verdicts are in Checker.
package discovery

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

var (
	// ErrNotFound: no override, not in PATH, and the login shell ran and
	// did not know the command either.
	ErrNotFound = errors.New("discovery: command not found")
	// ErrInvalidOverride: the explicit path is not an absolute path to an
	// executable regular file.
	ErrInvalidOverride = errors.New("discovery: invalid override")
	// ErrLoginShell: the login shell could not answer (did not start, timed
	// out, printed no markers). Transient: the command may well exist.
	ErrLoginShell = errors.New("discovery: login shell failed")
)

// Source says which step found the command.
type Source string

const (
	SourceOverride   Source = "override"
	SourcePATH       Source = "path"
	SourceLoginShell Source = "login_shell"
)

// Query names the command to find.
type Query struct {
	// Name is the command name, e.g. "claude". Letters, digits, ".", "_",
	// "+", "-" only: it ends up in a shell script.
	Name string
	// Override is an explicit path; it wins over everything else.
	Override string
	// EnvVar holds an explicit path when Override is empty. Default
	// AGENTD_<NAME>_PATH (upper case, other characters turned into "_").
	EnvVar string
}

// Location is a resolved command.
type Location struct {
	Path   string
	Source Source
	// LoginPATH is the PATH of the login shell when Source is
	// SourceLoginShell: such a CLI often runs only with that PATH (a script
	// whose interpreter is installed by a version manager), so whoever
	// starts it should export it.
	LoginPATH string
}

// EnvVarFor is the default override variable for a command name.
func EnvVarFor(name string) string {
	var b strings.Builder
	b.WriteString("AGENTD_")
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	b.WriteString("_PATH")
	return b.String()
}

// Resolver finds commands. The zero value is ready to use; it is safe for
// concurrent use.
type Resolver struct {
	// Environ is the daemon environment (default os.Environ). PATH, SHELL
	// and HOME are read from it, and helpers inherit it, minus the
	// daemon's own AGENTD_* and ARP_* variables.
	Environ func() []string
	// Shell overrides the login shell. Default: $SHELL when absolute and
	// executable, else /bin/zsh on darwin, /bin/bash on linux, /bin/sh.
	Shell string
	// ShellTimeout bounds one login shell run (default 10s).
	ShellTimeout time.Duration
	// TTL of cached results (default 30 min).
	TTL time.Duration
	// Now is the clock (default time.Now).
	Now func() time.Time
	// Grace bounds the shutdown of a helper after its timeout or exit
	// (default 500ms).
	Grace time.Duration

	mu    sync.Mutex
	cache map[cacheKey]cacheEntry
}

// DefaultResolver is used by Find and LoginPATH and by drivers that are not
// given a Resolver.
var DefaultResolver = &Resolver{}

// Find resolves q with DefaultResolver.
func Find(ctx context.Context, q Query) (Location, error) { return DefaultResolver.Find(ctx, q) }

// LoginPATH returns the login shell PATH with DefaultResolver.
func LoginPATH(ctx context.Context) (string, error) { return DefaultResolver.LoginPATH(ctx) }

type cacheKey struct{ name, path, shell, home string }

type cacheEntry struct {
	loc     Location
	expires time.Time
}

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

func (r *Resolver) environ() []string {
	if r.Environ != nil {
		return r.Environ()
	}
	return os.Environ()
}

func (r *Resolver) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Resolver) ttl() time.Duration {
	if r.TTL > 0 {
		return r.TTL
	}
	return 30 * time.Minute
}

func (r *Resolver) shellTimeout() time.Duration {
	if r.ShellTimeout > 0 {
		return r.ShellTimeout
	}
	return 10 * time.Second
}

func (r *Resolver) grace() time.Duration {
	if r.Grace > 0 {
		return r.Grace
	}
	return 500 * time.Millisecond
}

func getenv(env []string, key string) string {
	v := ""
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == key {
			v = val // the last one wins, as in exec
		}
	}
	return v
}

// shell picks the login shell.
func (r *Resolver) shell(env []string) string {
	if r.Shell != "" {
		return r.Shell
	}
	if s := getenv(env, "SHELL"); filepath.IsAbs(s) && isExecFile(s) {
		return s
	}
	switch runtime.GOOS {
	case "darwin":
		return "/bin/zsh"
	case "linux":
		return "/bin/bash"
	}
	return "/bin/sh"
}

// Find resolves a command name. See the package doc for the order.
func (r *Resolver) Find(ctx context.Context, q Query) (Location, error) {
	if !validName.MatchString(q.Name) {
		return Location{}, fmt.Errorf("discovery: invalid command name %q", q.Name)
	}
	env := r.environ()

	// 1. explicit override, checked at every call, never cached
	override, from := q.Override, "override"
	if override == "" {
		ev := q.EnvVar
		if ev == "" {
			ev = EnvVarFor(q.Name)
		}
		override, from = getenv(env, ev), ev
	}
	if override != "" {
		p, err := checkExecutable(override)
		if err != nil {
			return Location{}, fmt.Errorf("%w (%s): %w", ErrInvalidOverride, from, err)
		}
		return Location{Path: p, Source: SourceOverride}, nil
	}

	pathEnv, home := getenv(env, "PATH"), getenv(env, "HOME")
	shell := r.shell(env)
	key := cacheKey{name: q.Name, path: pathEnv, shell: shell, home: home}
	loc, fresh := r.cached(key)
	if fresh {
		return loc, nil
	}
	stale := loc // expired but still executable: kept for a flaky login shell

	// 2. the daemon's PATH
	if p, ok := lookPath(q.Name, pathEnv); ok {
		loc := Location{Path: p, Source: SourcePATH}
		r.store(key, loc)
		return loc, nil
	}

	// 3. the login shell
	out, err := r.loginShell(ctx, env, shell, home, q.Name)
	if err != nil {
		if stale.Path != "" && ctx.Err() == nil {
			// The shell failed (slow rc file, timeout), it did not say the
			// command is gone: one flake must not lose a working CLI.
			return stale, nil
		}
		return Location{}, err
	}
	if out.path != "" {
		r.store(cacheKey{path: pathEnv, shell: shell, home: home}, Location{LoginPATH: out.path})
	}
	if out.cmd == "" {
		return Location{}, fmt.Errorf("%w: %s", ErrNotFound, q.Name)
	}
	p, err := checkExecutable(out.cmd)
	if err != nil {
		// e.g. an alias the script could not remove, a relative path
		return Location{}, fmt.Errorf("%w: %s: login shell answered %q: %w", ErrNotFound, q.Name, out.cmd, err)
	}
	loc = Location{Path: p, Source: SourceLoginShell, LoginPATH: out.path}
	r.store(key, loc)
	return loc, nil
}

// LoginPATH returns the PATH of the user's login shell (cached for TTL), so
// the daemon can export it to service units and child processes (lesson 4).
func (r *Resolver) LoginPATH(ctx context.Context) (string, error) {
	env := r.environ()
	pathEnv, home := getenv(env, "PATH"), getenv(env, "HOME")
	shell := r.shell(env)
	key := cacheKey{path: pathEnv, shell: shell, home: home}
	r.mu.Lock()
	e, ok := r.cache[key]
	r.mu.Unlock()
	if ok && r.now().Before(e.expires) {
		return e.loc.LoginPATH, nil
	}
	out, err := r.loginShell(ctx, env, shell, home, "")
	if err != nil {
		return "", err
	}
	if out.path == "" {
		return "", fmt.Errorf("%w: empty PATH", ErrLoginShell)
	}
	r.store(key, Location{LoginPATH: out.path})
	return out.path, nil
}

// Forget drops every cached result (e.g. after the user asks for a rescan).
func (r *Resolver) Forget() {
	r.mu.Lock()
	r.cache = nil
	r.mu.Unlock()
}

// cached returns the entry for key and whether it is fresh. An entry whose
// file is gone (the CLI was updated or moved) is dropped; an expired one is
// returned with fresh == false, as a fallback should the login shell fail.
func (r *Resolver) cached(key cacheKey) (Location, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.cache[key]
	if !ok {
		return Location{}, false
	}
	if !isExecFile(e.loc.Path) {
		delete(r.cache, key)
		return Location{}, false
	}
	return e.loc, r.now().Before(e.expires)
}

func (r *Resolver) store(key cacheKey, loc Location) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cache == nil {
		r.cache = map[cacheKey]cacheEntry{}
	}
	r.cache[key] = cacheEntry{loc: loc, expires: r.now().Add(r.ttl())}
}

// lookPath searches the daemon's PATH like exec.LookPath, but on the given
// PATH value and skipping relative entries (no "." lookups).
func lookPath(name, pathEnv string) (string, bool) {
	for _, dir := range filepath.SplitList(pathEnv) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if p, err := checkExecutable(filepath.Join(dir, name)); err == nil {
			return p, true
		}
	}
	return "", false
}

// checkExecutable accepts only an absolute path to an executable regular
// file (symlinks followed). The directory is canonicalized and the result
// checked again; the file name itself is kept (a symlinked launcher may
// depend on its own name).
func checkExecutable(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%q is not an absolute path", p)
	}
	if err := execFile(p); err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil {
		return "", err
	}
	cp := filepath.Join(dir, filepath.Base(p))
	if err := execFile(cp); err != nil {
		return "", err
	}
	return cp, nil
}

func execFile(p string) error {
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%q is not a regular file", p)
	}
	if fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%q is not executable", p)
	}
	return nil
}

func isExecFile(p string) bool { return p != "" && execFile(p) == nil }

// ---------------------------------------------------------------- login shell

type shellAnswer struct {
	cmd  string // `command -v` output, trimmed; empty = unknown command
	path string // PATH of the login shell
}

// loginShell runs `shell -ilc script`. With name == "" only the PATH is
// asked for. The markers are built from two literals inside the script, so
// a shell that echoes its commands cannot forge them, and carry a random
// nonce.
func (r *Resolver) loginShell(ctx context.Context, env []string, shell, home, name string) (shellAnswer, error) {
	nonce := randomHex(8)
	marker := func(tag string) (script, printed string) {
		a, b := "__AGENTD_", tag+"_"+nonce+"__"
		return fmt.Sprintf("printf '%%s%%s\\n' '%s' '%s'", a, b), a + b
	}
	beginS, begin := marker("BEGIN")
	midS, mid := marker("MID")
	endS, end := marker("END")

	var script strings.Builder
	if name != "" {
		// An alias or function with the same name would shadow the binary.
		fmt.Fprintf(&script, "unalias %s 2>/dev/null; unset -f %s 2>/dev/null; ", name, name)
	}
	script.WriteString(beginS + "; ")
	if name != "" {
		fmt.Fprintf(&script, "command -v %s 2>/dev/null; ", name)
	}
	script.WriteString(midS + "; command printenv PATH; " + endS)

	res, err := run(ctx, runSpec{
		path:    shell,
		args:    []string{"-ilc", script.String()},
		dir:     workDir(home),
		env:     childEnv(env, nil),
		timeout: r.shellTimeout(),
		grace:   r.grace(),
		maxOut:  256 << 10,
	})
	if err != nil {
		return shellAnswer{}, fmt.Errorf("%w: %s: %w", ErrLoginShell, shell, err)
	}
	if res.timedOut {
		return shellAnswer{}, fmt.Errorf("%w: %s: timed out after %s", ErrLoginShell, shell, r.shellTimeout())
	}
	// Take the last complete marker block: rc files print before it.
	out := res.stdout
	i := strings.LastIndex(out, begin)
	if i < 0 {
		return shellAnswer{}, fmt.Errorf("%w: %s: no answer (exit %d): %s", ErrLoginShell, shell, res.exitCode, strings.TrimSpace(res.stderr))
	}
	rest := out[i+len(begin):]
	j := strings.Index(rest, mid)
	k := strings.Index(rest, end)
	if j < 0 || k < j {
		return shellAnswer{}, fmt.Errorf("%w: %s: incomplete answer (exit %d)", ErrLoginShell, shell, res.exitCode)
	}
	return shellAnswer{
		cmd:  lastLine(rest[:j]),
		path: lastLine(rest[j+len(mid) : k]),
	}, nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
