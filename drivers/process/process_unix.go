//go:build unix

// Package process is the only place in agent-daemon that starts child
// processes. It guarantees:
//   - the child runs in its own process group, and Stop terminates the whole
//     group (TERM, wait until the group is gone, then KILL);
//   - stdin is written from a dedicated goroutine (CLIs write before they
//     read: a synchronous write can deadlock against a full stdout pipe);
//   - stdout is read line by line with a high cap; an over-long line is
//     reported as ErrLineTooLong instead of hanging or killing the reader;
//   - a grandchild that keeps the stdout pipe open cannot block shutdown.
package process

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// ErrLineTooLong marks a stdout line longer than Spec.MaxLineBytes. The line
// content is discarded; reading continues with the next line.
var ErrLineTooLong = errors.New("process: stdout line too long")

// ErrStdinClosed is returned by Write after CloseStdin or after exit.
var ErrStdinClosed = errors.New("process: stdin closed")

// Spec describes the child.
type Spec struct {
	Path            string
	Args            []string // without argv[0]
	Dir             string
	Env             []string
	MaxLineBytes    int           // default 32 MiB
	StderrTailBytes int           // default 16 KiB
	DrainAfterExit  time.Duration // how long to wait for stdout EOF after exit, default 2s
}

// Line is one stdout line without the trailing newline.
type Line struct {
	Data []byte
	Err  error
}

// Proc is a running child.
type Proc struct {
	cmd  *exec.Cmd
	pgid int

	inMu     sync.Mutex
	inClosed bool
	inq      chan []byte
	stdin    io.WriteCloser

	lines     chan Line
	readDone  chan struct{}
	stdoutR   *os.File
	stderrR   *os.File
	errTail   *tail
	errDone   chan struct{}
	exited    chan struct{}
	exitCode  int
	waitErr   error
	stopOnce  sync.Once
	drainWait time.Duration
}

// Start launches the child.
func Start(spec Spec) (*Proc, error) {
	if spec.MaxLineBytes <= 0 {
		spec.MaxLineBytes = 32 << 20
	}
	if spec.StderrTailBytes <= 0 {
		spec.StderrTailBytes = 16 << 10
	}
	if spec.DrainAfterExit <= 0 {
		spec.DrainAfterExit = 2 * time.Second
	}

	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// Own pipes (not StdoutPipe) so that Wait never races the reader and a
	// grandchild holding the write end cannot block Wait.
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return nil, err
	}
	cmd.Stdout = outW
	cmd.Stderr = errW

	if err := cmd.Start(); err != nil {
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		return nil, err
	}
	outW.Close()
	errW.Close()

	p := &Proc{
		cmd:       cmd,
		pgid:      cmd.Process.Pid,
		inq:       make(chan []byte, 64),
		stdin:     stdin,
		lines:     make(chan Line, 256),
		readDone:  make(chan struct{}),
		stdoutR:   outR,
		stderrR:   errR,
		errTail:   &tail{max: spec.StderrTailBytes},
		errDone:   make(chan struct{}),
		exited:    make(chan struct{}),
		drainWait: spec.DrainAfterExit,
	}
	go p.writeLoop()
	go p.readLoop(spec.MaxLineBytes)
	go p.stderrLoop()
	go p.waitLoop()
	return p, nil
}

// Pid of the group leader (also the process group id).
func (p *Proc) Pid() int { return p.pgid }

// Lines delivers stdout lines; closed at EOF.
func (p *Proc) Lines() <-chan Line { return p.lines }

// Exited is closed when the leader has exited.
func (p *Proc) Exited() <-chan struct{} { return p.exited }

// ExitCode is valid after Exited is closed (-1 if killed by a signal).
func (p *Proc) ExitCode() int { return p.exitCode }

// StderrTail returns the last bytes written to stderr.
func (p *Proc) StderrTail() string {
	select {
	case <-p.errDone:
	case <-time.After(200 * time.Millisecond):
	}
	return p.errTail.String()
}

// Write queues b for stdin. It never blocks on the pipe itself.
func (p *Proc) Write(b []byte) error {
	p.inMu.Lock()
	defer p.inMu.Unlock()
	if p.inClosed {
		return ErrStdinClosed
	}
	select {
	case p.inq <- b:
		return nil
	case <-p.exited:
		return ErrStdinClosed
	}
}

// CloseStdin sends EOF after the queued writes.
func (p *Proc) CloseStdin() {
	p.inMu.Lock()
	defer p.inMu.Unlock()
	if !p.inClosed {
		p.inClosed = true
		close(p.inq)
	}
}

func (p *Proc) writeLoop() {
	for b := range p.inq {
		if _, err := p.stdin.Write(b); err != nil {
			// Child gone or not reading: drop the rest.
			for range p.inq {
			}
			break
		}
	}
	p.stdin.Close()
}

func (p *Proc) readLoop(max int) {
	defer close(p.readDone)
	defer close(p.lines)
	r := bufio.NewReaderSize(p.stdoutR, 64<<10)
	var buf []byte
	overflow := false
	for {
		chunk, err := r.ReadSlice('\n')
		if len(chunk) > 0 && !overflow {
			if len(buf)+len(chunk) > max+1 {
				overflow = true
				buf = nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		switch {
		case err == nil: // full line
			if overflow {
				p.lines <- Line{Err: ErrLineTooLong}
			} else {
				line := buf[:len(buf)-1]
				if n := len(line); n > 0 && line[n-1] == '\r' {
					line = line[:n-1]
				}
				p.lines <- Line{Data: line}
			}
			buf, overflow = nil, false
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default: // EOF or closed pipe
			if overflow {
				p.lines <- Line{Err: ErrLineTooLong}
			} else if len(buf) > 0 {
				p.lines <- Line{Data: buf}
			}
			return
		}
	}
}

func (p *Proc) stderrLoop() {
	defer close(p.errDone)
	_, _ = io.Copy(p.errTail, p.stderrR)
}

func (p *Proc) waitLoop() {
	err := p.cmd.Wait()
	p.waitErr = err
	p.exitCode = 0
	if p.cmd.ProcessState != nil {
		p.exitCode = p.cmd.ProcessState.ExitCode()
	}
	close(p.exited)
	// A grandchild may still hold the pipes: give the reader a grace period,
	// then force EOF.
	select {
	case <-p.readDone:
	case <-time.After(p.drainWait):
		p.stdoutR.Close()
	}
	select {
	case <-p.errDone:
	case <-time.After(p.drainWait):
		p.stderrR.Close()
	}
}

// GroupAlive reports whether any process of the group still exists.
func (p *Proc) GroupAlive() bool {
	err := syscall.Kill(-p.pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Stop terminates the whole process group: SIGTERM, wait up to grace for the
// group (not just the leader) to disappear, then SIGKILL. Safe to call more
// than once and after a natural exit (it then cleans up leftover descendants).
func (p *Proc) Stop(grace time.Duration) {
	p.stopOnce.Do(func() {
		p.CloseStdin()
		if !p.GroupAlive() {
			return
		}
		_ = syscall.Kill(-p.pgid, syscall.SIGTERM)
		if waitGroupGone(p, grace) {
			return
		}
		_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
		waitGroupGone(p, 5*time.Second)
	})
	<-p.exited
}

func waitGroupGone(p *Proc, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if !p.GroupAlive() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// tail keeps the last max bytes written.
type tail struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append([]byte(nil), t.buf[over:]...)
	}
	return len(b), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
