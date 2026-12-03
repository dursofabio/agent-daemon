//go:build unix

package discovery

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const cliName = "agentdfakecli"

// tempDir is t.TempDir with symlinks resolved (on macOS /var is /private/var).
func tempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func writeExec(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeCLI writes an executable answering --version.
func fakeCLI(t *testing.T, dir, version string) string {
	t.Helper()
	p := filepath.Join(dir, cliName)
	writeExec(t, p, "#!/bin/sh\necho 'fake cli "+version+" (test)'\n")
	return p
}

type fakeShell struct {
	path    string
	counter string
}

// runs reports how many times the fake shell was started.
func (f fakeShell) runs(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(f.counter)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "x")
}

// newFakeShell writes a login shell stand-in: it prints rc-file noise
// (including marker look-alikes), sets loginPATH, sources prelude (aliases,
// functions) and then runs the script it was given with -ilc.
func newFakeShell(t *testing.T, loginPATH, prelude string) fakeShell {
	t.Helper()
	dir := tempDir(t)
	f := fakeShell{path: filepath.Join(dir, "fakeshell"), counter: filepath.Join(dir, "counter")}
	pre := filepath.Join(dir, "prelude")
	if err := os.WriteFile(pre, []byte(prelude+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeExec(t, f.path, `#!/bin/sh
echo x >> '`+f.counter+`'
echo 'welcome back! last login: yesterday'
echo '__AGENTD_BEGIN_0000__'
echo 'rc noise on stderr' >&2
[ "$1" = "-ilc" ] || { echo "bad flags: $1" >&2; exit 64; }
PATH='`+loginPATH+`'; export PATH
exec /bin/sh -c ". '`+pre+`'
$2"
`)
	return f
}

// newResolver uses a fixed environment: the daemon PATH has no fake CLI.
func newResolver(t *testing.T, shell string, extra ...string) *Resolver {
	t.Helper()
	home := tempDir(t)
	env := append([]string{"PATH=/usr/bin:/bin", "HOME=" + home, "SHELL=/nonexistent/shell"}, extra...)
	return &Resolver{
		Environ:      func() []string { return env },
		Shell:        shell,
		ShellTimeout: 5 * time.Second,
		Grace:        200 * time.Millisecond,
	}
}

func TestLoginShellIgnoresRCNoise(t *testing.T) {
	bin := tempDir(t)
	want := fakeCLI(t, bin, "1.2.3")
	loginPATH := bin + ":/usr/bin:/bin"
	sh := newFakeShell(t, loginPATH, "echo 'more noise from the rc file'")
	r := newResolver(t, sh.path)

	loc, err := r.Find(context.Background(), Query{Name: cliName})
	if err != nil {
		t.Fatal(err)
	}
	if loc.Path != want || loc.Source != SourceLoginShell || loc.LoginPATH != loginPATH {
		t.Fatalf("location %+v, want path %s from the login shell with PATH %s", loc, want, loginPATH)
	}
}

// An alias or a function with the same name must not shadow the binary:
// `command -v` would print the alias or the bare name instead of a path.
func TestLoginShellNeutralizesAliasAndFunction(t *testing.T) {
	cases := map[string]string{
		"alias":    "alias " + cliName + "='echo shadowed'",
		"function": cliName + "() { echo shadowed; }",
	}
	for name, prelude := range cases {
		t.Run(name, func(t *testing.T) {
			bin := tempDir(t)
			want := fakeCLI(t, bin, "1.0.0")
			sh := newFakeShell(t, bin+":/usr/bin:/bin", prelude)
			loc, err := newResolver(t, sh.path).Find(context.Background(), Query{Name: cliName})
			if err != nil {
				t.Fatal(err)
			}
			if loc.Path != want {
				t.Fatalf("path %q, want %q", loc.Path, want)
			}
		})
	}
}

// Only an absolute path is accepted from the login shell.
func TestLoginShellRelativeAnswerRejected(t *testing.T) {
	bin := tempDir(t)
	fakeCLI(t, bin, "1.0.0")
	// A `command` function that answers with a relative path.
	prelude := `command() { if [ "$1" = -v ]; then echo "bin/` + cliName + `"; else "$@"; fi; }`
	sh := newFakeShell(t, bin+":/usr/bin:/bin", prelude)
	_, err := newResolver(t, sh.path).Find(context.Background(), Query{Name: cliName})
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "not an absolute path") {
		t.Fatalf("err = %v, want ErrNotFound for a relative path", err)
	}
}

func TestNotFoundAnywhere(t *testing.T) {
	sh := newFakeShell(t, tempDir(t)+":/usr/bin:/bin", "")
	_, err := newResolver(t, sh.path).Find(context.Background(), Query{Name: cliName})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// The directory is canonicalized; the file name is kept.
func TestSymlinkedBinaryDirIsCanonicalized(t *testing.T) {
	real := tempDir(t)
	want := fakeCLI(t, real, "1.0.0")
	link := filepath.Join(tempDir(t), "linked-bin")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	sh := newFakeShell(t, link+":/usr/bin:/bin", "")
	loc, err := newResolver(t, sh.path).Find(context.Background(), Query{Name: cliName})
	if err != nil {
		t.Fatal(err)
	}
	if loc.Path != want {
		t.Fatalf("path %q, want canonical %q", loc.Path, want)
	}

	// Same through the daemon PATH.
	r := newResolver(t, sh.path)
	r.Environ = func() []string { return []string{"PATH=" + link, "HOME=" + real} }
	loc, err = r.Find(context.Background(), Query{Name: cliName})
	if err != nil || loc.Path != want || loc.Source != SourcePATH {
		t.Fatalf("location %+v, err %v", loc, err)
	}
}

func TestDaemonPATHComesBeforeLoginShell(t *testing.T) {
	bin := tempDir(t)
	want := fakeCLI(t, bin, "1.0.0")
	sh := newFakeShell(t, "/usr/bin:/bin", "")
	r := newResolver(t, sh.path)
	r.Environ = func() []string { return []string{"PATH=relative/dir:" + bin, "HOME=" + bin} }
	loc, err := r.Find(context.Background(), Query{Name: cliName})
	if err != nil || loc.Path != want || loc.Source != SourcePATH || loc.LoginPATH != "" {
		t.Fatalf("location %+v, err %v", loc, err)
	}
	if n := sh.runs(t); n != 0 {
		t.Fatalf("login shell ran %d times", n)
	}
}

func TestOverride(t *testing.T) {
	bin := tempDir(t)
	cli := fakeCLI(t, bin, "1.0.0")
	other := filepath.Join(bin, "other")
	writeExec(t, other, "#!/bin/sh\n")
	notExec := filepath.Join(bin, "plain")
	if err := os.WriteFile(notExec, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sh := newFakeShell(t, "/usr/bin:/bin", "")
	ctx := context.Background()

	r := newResolver(t, sh.path, EnvVarFor(cliName)+"="+cli)
	if got := EnvVarFor(cliName); got != "AGENTD_AGENTDFAKECLI_PATH" {
		t.Fatalf("EnvVarFor = %q", got)
	}
	loc, err := r.Find(ctx, Query{Name: cliName})
	if err != nil || loc.Path != cli || loc.Source != SourceOverride {
		t.Fatalf("env override: %+v, %v", loc, err)
	}
	// The option wins over the variable.
	loc, err = r.Find(ctx, Query{Name: cliName, Override: other})
	if err != nil || loc.Path != other {
		t.Fatalf("option override: %+v, %v", loc, err)
	}
	// A custom variable name.
	r = newResolver(t, sh.path, "MY_CLI="+other)
	loc, err = r.Find(ctx, Query{Name: cliName, EnvVar: "MY_CLI"})
	if err != nil || loc.Path != other {
		t.Fatalf("custom variable: %+v, %v", loc, err)
	}
	// An invalid override is an error, never a fallback.
	for _, bad := range []string{"relative/" + cliName, notExec, bin, filepath.Join(bin, "missing")} {
		_, err := newResolver(t, sh.path).Find(ctx, Query{Name: cliName, Override: bad})
		if !errors.Is(err, ErrInvalidOverride) {
			t.Errorf("override %q: err = %v", bad, err)
		}
	}
	if n := sh.runs(t); n != 0 {
		t.Fatalf("login shell ran %d times", n)
	}
}

func TestInvalidName(t *testing.T) {
	for _, n := range []string{"", "a b", "x;rm", "$(id)", "-v", "a/b"} {
		if _, err := newResolver(t, "/bin/false").Find(context.Background(), Query{Name: n}); err == nil {
			t.Errorf("name %q accepted", n)
		}
	}
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestCacheTTLAndReResolveOnDeletedPath(t *testing.T) {
	dirA, dirB := tempDir(t), tempDir(t)
	inA := fakeCLI(t, dirA, "1.0.0")
	sh := newFakeShell(t, dirA+":"+dirB+":/usr/bin:/bin", "")
	r := newResolver(t, sh.path)
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	r.Now = clock.Now
	ctx := context.Background()

	find := func(want string, runs int) {
		t.Helper()
		loc, err := r.Find(ctx, Query{Name: cliName})
		if err != nil || loc.Path != want {
			t.Fatalf("location %+v, err %v, want %s", loc, err, want)
		}
		if n := sh.runs(t); n != runs {
			t.Fatalf("login shell ran %d times, want %d", n, runs)
		}
	}
	find(inA, 1)
	clock.Advance(29 * time.Minute)
	find(inA, 1) // cached
	clock.Advance(2 * time.Minute)
	find(inA, 2) // expired

	// The CLI moved (an update): the cached path is gone, resolve again.
	if err := os.Remove(inA); err != nil {
		t.Fatal(err)
	}
	inB := fakeCLI(t, dirB, "2.0.0")
	find(inB, 3)
	find(inB, 3)

	// A different daemon PATH is a different key.
	env := []string{"PATH=/bin", "HOME=" + dirA}
	r.Environ = func() []string { return env }
	find(inB, 4)

	r.Forget()
	find(inB, 5)

	// After the TTL a failing login shell does not lose a CLI that is still
	// there; one that answers "unknown" does.
	working, err := os.ReadFile(sh.path)
	if err != nil {
		t.Fatal(err)
	}
	writeExec(t, sh.path, "#!/bin/sh\necho x >> '"+sh.counter+"'\nexit 1\n")
	clock.Advance(31 * time.Minute)
	find(inB, 6)
	writeExec(t, sh.path, string(working))
	if err := os.Remove(inB); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Find(ctx, Query{Name: cliName}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestLoginPATH(t *testing.T) {
	want := "/opt/fake/bin:/usr/bin:/bin"
	sh := newFakeShell(t, want, "echo noise")
	r := newResolver(t, sh.path)
	for range 2 {
		got, err := r.LoginPATH(context.Background())
		if err != nil || got != want {
			t.Fatalf("LoginPATH = %q, %v", got, err)
		}
	}
	if n := sh.runs(t); n != 1 {
		t.Fatalf("login shell ran %d times, want 1 (cached)", n)
	}
}

func processGone(pid int) bool {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func readPid(t *testing.T, p string) int {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// A login shell that hangs (an rc file waiting on something) is killed with
// its whole group when the timeout expires.
func TestHungLoginShellIsKilled(t *testing.T) {
	dir := tempDir(t)
	shell := filepath.Join(dir, "hung")
	writeExec(t, shell, `#!/bin/sh
trap '' TERM
echo $$ > '`+dir+`/leader'
sleep 30 &
echo $! > '`+dir+`/child'
wait
`)
	r := newResolver(t, shell)
	r.ShellTimeout = 1500 * time.Millisecond // a new executable may be scanned by the OS first
	begin := time.Now()
	_, err := r.Find(context.Background(), Query{Name: cliName})
	if !errors.Is(err, ErrLoginShell) || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrLoginShell", err)
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Fatalf("took %s", d)
	}
	for _, f := range []string{"leader", "child"} {
		if pid := readPid(t, filepath.Join(dir, f)); !processGone(pid) {
			t.Errorf("%s (pid %d) still alive", f, pid)
		}
	}
}

func TestContextCancelStopsLoginShell(t *testing.T) {
	dir := tempDir(t)
	shell := filepath.Join(dir, "hung")
	writeExec(t, shell, "#!/bin/sh\nexec sleep 30\n")
	r := newResolver(t, shell)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	begin := time.Now()
	_, err := r.Find(ctx, Query{Name: cliName})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(begin) > 5*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(begin))
	}
}
