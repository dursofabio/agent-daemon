//go:build unix

package discovery

import (
	"bytes"
	"context"
	"os"
	"strings"
	"time"

	"github.com/dursofabio/agent-daemon/drivers/process"
)

// runSpec is a short-lived helper process: a login shell or a version probe.
type runSpec struct {
	path    string
	args    []string
	dir     string
	env     []string
	timeout time.Duration
	// grace bounds every wait after the timeout or the exit: TERM-to-KILL,
	// leftovers of the group, and grandchildren that keep the pipes open
	// (the equivalent of exec.Cmd.WaitDelay, lesson 3).
	grace  time.Duration
	maxOut int // bytes of stdout kept; the rest is drained and dropped
}

type runResult struct {
	stdout   string
	stderr   string
	exitCode int
	timedOut bool
}

// run starts the helper through drivers/process (the only package that
// starts processes), closes its stdin at once (an rc file that prompts gets
// EOF instead of hanging), always drains stdout so a noisy child can never
// block the reader, and kills the whole group on timeout or ctx cancel.
func run(ctx context.Context, rs runSpec) (runResult, error) {
	p, err := process.Start(process.Spec{
		Path:            rs.path,
		Args:            rs.args,
		Dir:             rs.dir,
		Env:             rs.env,
		MaxLineBytes:    64 << 10,
		StderrTailBytes: 4 << 10,
		DrainAfterExit:  rs.grace,
		LeftoverGrace:   rs.grace,
	})
	if err != nil {
		return runResult{}, err
	}
	p.CloseStdin()

	var buf bytes.Buffer
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		for l := range p.Lines() {
			if l.Err != nil || buf.Len()+len(l.Data)+1 > rs.maxOut {
				continue // keep draining: a blocked reader would hang the child
			}
			buf.Write(l.Data)
			buf.WriteByte('\n')
		}
	}()

	timer := time.NewTimer(rs.timeout)
	defer timer.Stop()
	var res runResult
	var ctxErr error
	select {
	case <-p.Exited():
	case <-timer.C:
		res.timedOut = true
		p.Stop(rs.grace)
	case <-ctx.Done():
		ctxErr = ctx.Err()
		p.Stop(rs.grace)
	}
	<-p.Exited()
	// Lines is closed at EOF, or at the latest grace after the exit when a
	// process that left the group still holds the pipe.
	<-collected
	res.stdout = buf.String()
	res.stderr = p.StderrTail()
	res.exitCode = p.ExitCode()
	return res, ctxErr
}

// childEnv is environ without the daemon's own variables (device token,
// server URL...), with the given overrides applied.
func childEnv(environ []string, set map[string]string) []string {
	out := make([]string, 0, len(environ)+len(set))
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "AGENTD_") || strings.HasPrefix(k, "ARP_") {
			continue
		}
		if _, ok := set[k]; ok {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range set {
		if v != "" {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// workDir is where helpers run: HOME, so that per-directory version
// selection of version managers does not depend on the daemon's cwd.
func workDir(home string) string {
	if home != "" {
		if fi, err := os.Stat(home); err == nil && fi.IsDir() {
			return home
		}
	}
	return "/"
}
