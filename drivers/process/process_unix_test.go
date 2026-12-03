//go:build unix

package process

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
	raw, _ := os.ReadFile(pidFile)
	child, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if child == 0 {
		t.Fatal("no child pid")
	}
	start := time.Now()
	p.Stop(300 * time.Millisecond)
	if p.GroupAlive() {
		t.Fatal("group still alive after Stop")
	}
	if err := syscall.Kill(child, 0); err == nil {
		t.Fatalf("grandchild %d survived", child)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("Stop took %s", time.Since(start))
	}
}

// A grandchild that keeps stdout open must not block Lines() forever after
// the leader exits.
func TestGrandchildHoldingPipeDoesNotBlock(t *testing.T) {
	p, err := Start(Spec{
		Path:           "/bin/sh",
		Args:           []string{"-c", `sleep 300 & echo fine`},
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
	p.Stop(200 * time.Millisecond) // cleans the leftover sleep
	if p.GroupAlive() {
		t.Fatal("leftover descendants")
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
