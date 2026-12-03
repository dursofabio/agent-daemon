//go:build unix

package process

import (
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

func collect(p *Proc) []Line {
	var out []Line
	for l := range p.Lines() {
		out = append(out, l)
	}
	return out
}

func TestEchoesStdinLineByLine(t *testing.T) {
	p, err := Start(Spec{Path: "/bin/cat"})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"uno\n", "due\r\n", "tre"} {
		if err := p.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	p.CloseStdin()
	lines := collect(p)
	<-p.Exited()
	got := []string{}
	for _, l := range lines {
		got = append(got, string(l.Data))
	}
	if strings.Join(got, ",") != "uno,due,tre" {
		t.Fatalf("got %q", got)
	}
	if err := p.Write([]byte("x")); !errors.Is(err, ErrStdinClosed) {
		t.Fatalf("write after close: %v", err)
	}
}

// A line over the cap is reported as an error, and reading continues.
func TestLineTooLongDoesNotHang(t *testing.T) {
	p, err := Start(Spec{
		Path:         "/bin/sh",
		Args:         []string{"-c", `head -c 300000 /dev/zero | tr '\0' a; echo; echo dopo`},
		MaxLineBytes: 100000,
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := collect(p)
	if len(lines) != 2 || !errors.Is(lines[0].Err, ErrLineTooLong) || string(lines[1].Data) != "dopo" {
		t.Fatalf("unexpected lines: %d %v", len(lines), lines)
	}
}

// Big but legal lines (above bufio.Scanner's 64 KiB default) pass through.
func TestLargeLineWithinCap(t *testing.T) {
	p, err := Start(Spec{Path: "/bin/sh", Args: []string{"-c", `head -c 1000000 /dev/zero | tr '\0' b; echo`}})
	if err != nil {
		t.Fatal(err)
	}
	lines := collect(p)
	if len(lines) != 1 || len(lines[0].Data) != 1000000 {
		t.Fatalf("got %d lines", len(lines))
	}
}

// Stop must kill the grandchild too, not just the leader.
func TestStopKillsWholeGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	p, err := Start(Spec{
		Path: "/bin/sh",
		// The grandchild ignores TERM: only the KILL phase can stop it.
		Args: []string{"-c", `(trap '' TERM; sleep 300) & echo $! > ` + pidFile + `; echo pronto; wait`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if l := <-p.Lines(); string(l.Data) != "pronto" {
		t.Fatalf("got %q", l.Data)
	}
	child := readPid(t, pidFile)
	start := time.Now()
	p.Stop(300 * time.Millisecond)
	if p.GroupAlive() {
		t.Fatal("group still alive after Stop")
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("Stop took %s", time.Since(start))
	}
	// Stop returns once the grandchild is dead; reaping its zombie is up to
	// init.
	waitDead(t, child)
}

// A grandchild that keeps stdout open must not block Lines() forever after
// the leader exits: it gets DrainAfterExit, then it is terminated before the
// leader is reaped, which closes the pipe.
func TestGrandchildHoldingPipeDoesNotBlock(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	p, err := Start(Spec{
		Path:           "/bin/sh",
		Args:           []string{"-c", `sleep 300 & echo $! > ` + pidFile + `; echo fine`},
		DrainAfterExit: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan []Line)
	go func() { done <- collect(p) }()
	select {
	case lines := <-done:
		if len(lines) != 1 || string(lines[0].Data) != "fine" {
			t.Fatalf("got %v", lines)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader blocked by grandchild")
	}
	<-p.Exited()
	waitDead(t, readPid(t, pidFile))
}

// A process that left the group (setsid) cannot be signalled through it, but
// it still must not keep Lines() open: after the reap the reader gets
// DrainAfterExit, then its pipe is closed.
func TestEscapedGrandchildHoldingPipeDoesNotBlock(t *testing.T) {
	p, err := Start(Spec{
		Path:           "/bin/sh",
		Args:           []string{"-c", `"$0" -test.run=^$ & read _; exit 0`, os.Args[0]},
		Env:            append(os.Environ(), escapeeEnv+"=1"),
		DrainAfterExit: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	l := <-p.Lines() // the escapee prints its pid once it has left the group
	esc, _ := strconv.Atoi(string(l.Data))
	if esc == 0 {
		t.Fatalf("got %q", l.Data)
	}
	t.Cleanup(func() { _ = syscall.Kill(esc, syscall.SIGKILL) })
	p.CloseStdin() // the leader exits
	<-p.Exited()
	done := make(chan struct{})
	go func() { collect(p); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("reader blocked by a grandchild outside the group")
	}
	if syscall.Kill(esc, 0) != nil {
		t.Fatal("precondition: the escapee should still be running")
	}
}

const escapeeEnv = "AGENTD_PROCESS_TEST_ESCAPEE"

func TestMain(m *testing.M) {
	if os.Getenv(escapeeEnv) == "1" {
		// Helper for TestEscapedGrandchildHoldingPipeDoesNotBlock: leave the
		// process group, report, and hold stdout open.
		if _, err := syscall.Setsid(); err != nil {
			os.Exit(2)
		}
		os.Stdout.WriteString(strconv.Itoa(os.Getpid()) + "\n")
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func readPid(t *testing.T, path string) int {
	t.Helper()
	raw, _ := os.ReadFile(path)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if pid == 0 {
		t.Fatal("no child pid")
	}
	return pid
}

// waitDead waits for pid to disappear. A killed orphan is reaped by init,
// which may take a moment.
func waitDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("process %d survived", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestExitCodeAndStderr(t *testing.T) {
	p, err := Start(Spec{Path: "/bin/sh", Args: []string{"-c", `echo boom >&2; exit 3`}})
	if err != nil {
		t.Fatal(err)
	}
	collect(p)
	<-p.Exited()
	if p.ExitCode() != 3 {
		t.Fatalf("exit %d", p.ExitCode())
	}
	if !strings.Contains(p.StderrTail(), "boom") {
		t.Fatalf("stderr %q", p.StderrTail())
	}
}

// killRecorder replaces syscall.Kill for one test and records the signals
// sent to process groups. Tests using it must not run in parallel.
type killRecorder struct {
	mu         sync.Mutex
	calls      map[int][]syscall.Signal // by pgid
	afterReaps []string
}

func recordKills(t *testing.T) *killRecorder {
	t.Helper()
	r := &killRecorder{calls: map[int][]syscall.Signal{}}
	hook := func(pid int, sig syscall.Signal) error {
		if pid < 0 {
			reaped := leaderReaped(-pid) // the leader is our child: was it reaped already?
			r.mu.Lock()
			r.calls[-pid] = append(r.calls[-pid], sig)
			if reaped {
				r.afterReaps = append(r.afterReaps, strconv.Itoa(pid)+"/"+sig.String())
			}
			r.mu.Unlock()
		}
		return syscall.Kill(pid, sig)
	}
	killHook.Store(&hook)
	t.Cleanup(func() {
		killHook.Store(nil)
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.afterReaps) > 0 {
			t.Errorf("group signalled after its leader was reaped: %v", r.afterReaps)
		}
	})
	return r
}

// take returns and forgets the signals sent to group pgid.
func (r *killRecorder) take(pgid int) []syscall.Signal {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.calls[pgid]
	delete(r.calls, pgid)
	return c
}

// Lesson 2: once the leader has been reaped its pid, and so the group id, may
// be reused by an unrelated process that becomes leader of its own group.
// After Exited (the reap) neither Stop nor GroupAlive may signal the group id
// again: not with a real signal, not even with the probe signal 0.
func TestNoSignalToGroupAfterReap(t *testing.T) {
	r := recordKills(t)
	p, err := Start(Spec{Path: "/bin/sh", Args: []string{"-c", "exit 0"}})
	if err != nil {
		t.Fatal(err)
	}
	collect(p)
	<-p.Exited()
	r.take(p.Pid()) // probes made before the reap are legitimate
	if p.GroupAlive() {
		t.Fatal("GroupAlive after reap")
	}
	p.Stop(time.Second)
	p.Stop(time.Second)
	if c := r.take(p.Pid()); len(c) != 0 {
		t.Fatalf("signals sent after the reap: %v", c)
	}
	if p.ExitCode() != 0 {
		t.Fatalf("exit %d", p.ExitCode())
	}
}

// Same after a Stop that raced the leader's own exit: the reap is the line
// after which nothing is sent.
func TestNoSignalAfterReapWhenStopped(t *testing.T) {
	r := recordKills(t)
	p, err := Start(Spec{Path: "/bin/sh", Args: []string{"-c", "echo pronto; sleep 300"}})
	if err != nil {
		t.Fatal(err)
	}
	<-p.Lines()
	p.Stop(200 * time.Millisecond)
	if c := r.take(p.Pid()); len(c) == 0 || c[0] != syscall.SIGTERM {
		t.Fatalf("signals %v, want SIGTERM first", c)
	}
	if p.GroupAlive() {
		t.Fatal("GroupAlive after Stop")
	}
	p.Stop(200 * time.Millisecond)
	if c := r.take(p.Pid()); len(c) != 0 {
		t.Fatalf("signals sent after the reap: %v", c)
	}
	if p.ExitCode() != -1 {
		t.Fatalf("exit %d, want -1 (killed by signal)", p.ExitCode())
	}
}

// Lesson 2: a leftover that ignores TERM and has closed its pipes is still
// killed after a natural exit of the leader, without anybody calling Stop,
// and before the leader is reaped (so the group id was still ours).
func TestLeftoverKilledAfterNaturalExit(t *testing.T) {
	r := recordKills(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	p, err := Start(Spec{
		Path:           "/bin/sh",
		Args:           []string{"-c", `(trap '' TERM; exec sleep 300) </dev/null >/dev/null 2>&1 & echo $! > ` + pidFile + `; exit 5`},
		DrainAfterExit: 100 * time.Millisecond,
		LeftoverGrace:  100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	collect(p)
	select {
	case <-p.Exited():
	case <-time.After(10 * time.Second):
		t.Fatal("Exited not closed")
	}
	if p.ExitCode() != 5 {
		t.Fatalf("exit %d", p.ExitCode())
	}
	var sent []syscall.Signal
	for _, s := range r.take(p.Pid()) {
		if s != 0 {
			sent = append(sent, s)
		}
	}
	if len(sent) != 2 || sent[0] != syscall.SIGTERM || sent[1] != syscall.SIGKILL {
		t.Fatalf("signals %v, want TERM then KILL", sent)
	}
	waitDead(t, readPid(t, pidFile))
}
