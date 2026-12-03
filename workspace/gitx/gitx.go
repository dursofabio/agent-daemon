//go:build unix

// Package gitx is a minimal wrapper around the git CLI.
//
// Every invocation goes through drivers/process, so a timeout terminates the
// whole process group (git spawns helpers: filters, credential helpers, ssh).
// git always runs non-interactively: no terminal prompts, no askpass, no
// pager, no editor, C locale, and with the user's hooks disabled. Repository
// location variables inherited from the daemon's environment (GIT_DIR,
// GIT_INDEX_FILE…) are stripped so that a call only ever acts on its Dir.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/dursofabio/agent-daemon/drivers/process"
)

// DefaultTimeout bounds a single git invocation when neither Options.Timeout
// nor Cmd.Timeout is set.
const DefaultTimeout = 2 * time.Minute

// stopGrace is how long a timed-out git group gets between TERM and KILL.
const stopGrace = time.Second

// ErrTimeout marks an invocation killed because its timeout expired.
var ErrTimeout = errors.New("gitx: git timed out")

// Options configures a Git.
type Options struct {
	// Binary is the git executable: an absolute path, or a name resolved via
	// the daemon's PATH. Default "git".
	Binary string
	// Timeout is the default per-invocation timeout. Default DefaultTimeout.
	Timeout time.Duration
	// Env holds extra KEY=VALUE entries added to every invocation (after the
	// inherited environment, before the fixed non-interactive overrides).
	Env []string
}

// Git runs git commands. It is safe for concurrent use.
type Git struct {
	bin     string
	timeout time.Duration
	env     []string
}

// New returns a Git configured with opts.
func New(opts Options) *Git {
	g := &Git{bin: opts.Binary, timeout: opts.Timeout, env: append([]string(nil), opts.Env...)}
	if g.bin == "" {
		g.bin = "git"
	}
	if g.timeout <= 0 {
		g.timeout = DefaultTimeout
	}
	return g
}

// Cmd is a single git invocation.
type Cmd struct {
	Dir     string        // working directory; required
	Args    []string      // arguments after the fixed global options
	Env     []string      // extra KEY=VALUE entries for this call (win over everything but the fixed overrides)
	Stdin   []byte        // written to stdin, then EOF; nil means immediate EOF
	Timeout time.Duration // overrides the default timeout when > 0
}

// Error is a git invocation that ran but failed (non-zero exit, killed, or
// stdout unreadable).
type Error struct {
	Args     []string
	Dir      string
	ExitCode int    // -1 when killed by a signal
	Stderr   string // tail of stderr
	Err      error  // ErrTimeout, a context error, or a read error; may be nil
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("git %s: exit %d", strings.Join(e.Args, " "), e.ExitCode)
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	if s := strings.TrimSpace(e.Stderr); s != "" {
		msg += ": " + s
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Err }

// ExitCode returns the exit code carried by err if it is (or wraps) an
// *Error, and -1 otherwise.
func ExitCode(err error) int {
	var ge *Error
	if errors.As(err, &ge) {
		return ge.ExitCode
	}
	return -1
}

// globalArgs are prepended to every invocation.
//   - core.hooksPath=/dev/null: the user's hooks never run under the daemon
//     (post-checkout on worktree add, pre-commit/commit-msg on commits).
//   - commit.gpgsign=false / tag.gpgsign=false: internal commits never try to
//     sign (a signing program that prompts or fails would break finalize).
//   - core.fsmonitor=false: do not start a filesystem monitor daemon in the
//     user's repository.
//   - gc.auto=0 / maintenance.auto=false: never trigger background
//     maintenance in the user's repository.
var globalArgs = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "commit.gpgsign=false",
	"-c", "tag.gpgsign=false",
	"-c", "core.fsmonitor=false",
	"-c", "gc.auto=0",
	"-c", "maintenance.auto=false",
	"--no-pager",
}

// strippedEnv are inherited variables that would redirect git away from Dir
// or change its behaviour behind our back.
var strippedEnv = map[string]bool{
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_INDEX_FILE":                   true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_COMMON_DIR":                   true,
	"GIT_NAMESPACE":                    true,
	"GIT_PREFIX":                       true,
	"GIT_QUARANTINE_PATH":              true,
	"GIT_EXEC_PATH":                    true,
	"GIT_LITERAL_PATHSPECS":            true,
	"GIT_GLOB_PATHSPECS":               true,
	"GIT_NOGLOB_PATHSPECS":             true,
	"GIT_ICASE_PATHSPECS":              true,
}

// fixedEnv always wins.
var fixedEnv = []string{
	"GIT_TERMINAL_PROMPT=0",
	"GCM_INTERACTIVE=never",
	"GIT_ASKPASS=", // empty (not unset) stops git's askpass lookup chain
	"SSH_ASKPASS=",
	"GIT_PAGER=cat",
	"PAGER=cat",
	"GIT_EDITOR=true",
	"GIT_SEQUENCE_EDITOR=true",
	"GIT_MERGE_AUTOEDIT=no",
	"GIT_OPTIONAL_LOCKS=0", // reads (status, diff) must not rewrite the user's index
	"LC_ALL=C",
	"LANGUAGE=C",
}

func (g *Git) environ(extra []string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strippedEnv[k] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, g.env...)
	env = append(env, extra...)
	env = append(env, fixedEnv...)
	return dedupEnv(env)
}

// dedupEnv keeps the last occurrence of every key, preserving order.
func dedupEnv(env []string) []string {
	last := make(map[string]int, len(env))
	for i, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		last[k] = i
	}
	out := env[:0:0]
	for i, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if last[k] == i {
			out = append(out, kv)
		}
	}
	return out
}

// Exec runs c and returns its stdout. Lines are re-joined with "\n" (every
// line, including the last, ends with "\n"); use -z output where exact bytes
// matter. A non-zero exit, a timeout or a cancelled ctx returns an *Error.
func (g *Git) Exec(ctx context.Context, c Cmd) ([]byte, error) {
	if c.Dir == "" {
		return nil, errors.New("gitx: Cmd.Dir is required")
	}
	timeout := g.timeout
	if c.Timeout > 0 {
		timeout = c.Timeout
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := append(append([]string(nil), globalArgs...), c.Args...)
	p, err := process.Start(process.Spec{
		Path:           g.bin,
		Args:           args,
		Dir:            c.Dir,
		Env:            g.environ(c.Env),
		DrainAfterExit: time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("gitx: start %s: %w", g.bin, err)
	}
	defer p.Stop(stopGrace) // no-op after a natural exit: process already cleaned the group
	if c.Stdin != nil {
		_ = p.Write(c.Stdin)
	}
	p.CloseStdin()

	var out bytes.Buffer
	var readErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		for l := range p.Lines() {
			if l.Err != nil {
				readErr = l.Err
				continue
			}
			out.Write(l.Data)
			out.WriteByte('\n')
		}
	}()

	var waitErr error
	select {
	case <-p.Exited():
	case <-ctx.Done():
		p.Stop(stopGrace)
		// The caller's own cancellation or deadline wins over our timeout.
		waitErr = parent.Err()
		if waitErr == nil {
			waitErr = ErrTimeout
		}
	}
	<-done

	code := p.ExitCode()
	if waitErr == nil && readErr != nil {
		waitErr = readErr
	}
	if waitErr != nil || code != 0 {
		return out.Bytes(), &Error{
			Args:     c.Args,
			Dir:      c.Dir,
			ExitCode: code,
			Stderr:   p.StderrTail(),
			Err:      waitErr,
		}
	}
	return out.Bytes(), nil
}

// Run runs git args in dir and returns stdout with trailing newlines trimmed.
func (g *Git) Run(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := g.Exec(ctx, Cmd{Dir: dir, Args: args})
	return strings.TrimRight(string(out), "\n"), err
}

// SplitZ splits -z output into its NUL-terminated records.
func SplitZ(out []byte) []string {
	// Exec appends "\n" after the final (unterminated) line; drop it.
	s := strings.TrimSuffix(string(out), "\n")
	s = strings.TrimSuffix(s, "\x00")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\x00")
}

// SetSkipWorktree sets (on=true) or clears the skip-worktree bit for paths
// in the index of the worktree at dir. Paths are relative to dir and taken
// literally (no globbing). Paths that are not tracked are ignored: the bit
// only exists on index entries.
func (g *Git) SetSkipWorktree(ctx context.Context, dir string, paths []string, on bool) error {
	if len(paths) == 0 {
		return nil
	}
	lit := []string{"GIT_LITERAL_PATHSPECS=1"}
	out, err := g.Exec(ctx, Cmd{
		Dir:  dir,
		Env:  lit,
		Args: append([]string{"ls-files", "-z", "--full-name", "--"}, paths...),
	})
	if err != nil {
		return err
	}
	tracked := SplitZ(out)
	if len(tracked) == 0 {
		return nil
	}
	// ls-files --full-name reports top-level-relative paths, so update-index
	// runs from the top level.
	flag := "--no-skip-worktree"
	if on {
		flag = "--skip-worktree"
	}
	var stdin bytes.Buffer
	for _, p := range tracked {
		stdin.WriteString(p)
		stdin.WriteByte(0)
	}
	top, err := g.Run(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	_, err = g.Exec(ctx, Cmd{
		Dir:   top,
		Env:   lit,
		Args:  []string{"update-index", flag, "-z", "--stdin"},
		Stdin: stdin.Bytes(),
	})
	return err
}

// Version returns the output of `git --version`.
func (g *Git) Version(ctx context.Context) (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		dir = "/"
	}
	return g.Run(ctx, dir, "--version")
}
