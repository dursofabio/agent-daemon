//go:build unix

package discovery

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseVersion(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"2.1.332 (Claude Code)\n", "2.1.332", true},
		{"codex-cli 0.98.0", "0.98.0", true},
		{"tool v1.2.3-beta.1+build.5", "1.2.3-beta.1+build.5", true},
		{"warning: something\nversion 10.20\n", "10.20", true},
		{"x2.3.4", "", false}, // glued to a word: not a version
		{"version 7", "", false},
		{"", "", false},
		{"no version here", "", false},
	}
	for _, tc := range cases {
		got, ok := ParseVersion(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseVersion(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"2.1.332", "2.1.332", 0},
		{"2.1.333", "2.1.332", 1},
		{"2.1.40", "2.1.332", -1}, // numeric, not lexical
		{"2.2", "2.1.999", 1},
		{"1.2", "1.2.0", 0},
		{"v1.2.3", "1.2.3", 0},
		{"1.2.3-beta.1", "1.2.3", 0}, // suffix ignored
		{"10.0.0", "9.99.99", 1},
		{"1.99999999999999999999999", "1.99999999999999999999998", 1}, // no overflow
		{"01.2", "1.2", 0},
	}
	for _, tc := range cases {
		got, err := CompareVersions(tc.a, tc.b)
		if err != nil || got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, %v; want %d", tc.a, tc.b, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "abc", "-1.2"} {
		if _, err := CompareVersions(bad, "1.0"); err == nil {
			t.Errorf("CompareVersions(%q) accepted", bad)
		}
	}
}

func overrideChecker(t *testing.T) *Checker {
	t.Helper()
	return &Checker{Resolver: newResolver(t, "/bin/false"), ProbeTimeout: 5 * time.Second}
}

func TestCheckerVersionBelowMinimum(t *testing.T) {
	cli := fakeCLI(t, tempDir(t), "2.1.40")
	c := overrideChecker(t)
	q := Query{Name: cliName, Override: cli}

	rep := c.Check(context.Background(), q, "2.1.332")
	if rep.Verdict != VerdictUnavailable || rep.Reason != ReasonVersionBelowMinimum || rep.Version != "2.1.40" {
		t.Fatalf("report %+v", rep)
	}
	rep = c.Check(context.Background(), q, "2.1.4")
	if rep.Verdict != VerdictAvailable || rep.Reason != ReasonNone || rep.Location.Path != cli {
		t.Fatalf("report %+v", rep)
	}
	rep = c.Check(context.Background(), q, "")
	if rep.Verdict != VerdictAvailable {
		t.Fatalf("report %+v", rep)
	}
}

// A flaky probe is "unknown" until it fails ConfirmAfter times in a row.
func TestCheckerConfirmsFailures(t *testing.T) {
	dir := tempDir(t)
	cli := filepath.Join(dir, cliName)
	good := "#!/bin/sh\necho '3.0.1'\n"
	bad := "#!/bin/sh\necho 'boom' >&2\nexit 2\n"
	writeExec(t, cli, good)
	c := overrideChecker(t)
	q := Query{Name: cliName, Override: cli}
	ctx := context.Background()

	if rep := c.Check(ctx, q, "3.0"); rep.Verdict != VerdictAvailable {
		t.Fatalf("report %+v", rep)
	}
	writeExec(t, cli, bad)
	for i := 1; i <= 2; i++ {
		rep := c.Check(ctx, q, "3.0")
		if rep.Verdict != VerdictUnknown || rep.ConsecutiveFailures != i || rep.Version != "3.0.1" || rep.Err == nil {
			t.Fatalf("failure %d: report %+v", i, rep)
		}
	}
	rep := c.Check(ctx, q, "3.0")
	if rep.Verdict != VerdictUnavailable || rep.Reason != ReasonCannotExecute || rep.ConsecutiveFailures != 3 {
		t.Fatalf("report %+v", rep)
	}
	// One success resets the count.
	writeExec(t, cli, good)
	if rep := c.Check(ctx, q, "3.0"); rep.Verdict != VerdictAvailable || rep.ConsecutiveFailures != 0 {
		t.Fatalf("report %+v", rep)
	}
	writeExec(t, cli, bad)
	if rep := c.Check(ctx, q, "3.0"); rep.Verdict != VerdictUnknown || rep.ConsecutiveFailures != 1 {
		t.Fatalf("report %+v", rep)
	}
}

func TestCheckerNotInstalled(t *testing.T) {
	sh := newFakeShell(t, "/usr/bin:/bin", "")
	c := &Checker{Resolver: newResolver(t, sh.path)}
	rep := c.Check(context.Background(), Query{Name: cliName}, "")
	if rep.Verdict != VerdictNotInstalled || !errors.Is(rep.Err, ErrNotFound) {
		t.Fatalf("report %+v", rep)
	}
}

func TestProbeUnparsableOutputIsFailure(t *testing.T) {
	cli := filepath.Join(tempDir(t), cliName)
	writeExec(t, cli, "#!/bin/sh\necho 'hello'\n")
	if _, err := overrideChecker(t).Probe(context.Background(), Location{Path: cli}); err == nil {
		t.Fatal("no error for an output without a version")
	}
}

// Lesson 3: a hung probe is killed with its group at the timeout.
func TestProbeTimeoutKillsGroup(t *testing.T) {
	dir := tempDir(t)
	cli := filepath.Join(dir, cliName)
	writeExec(t, cli, `#!/bin/sh
trap '' TERM
echo $$ > '`+dir+`/leader'
sleep 30 &
echo $! > '`+dir+`/child'
wait
`)
	c := overrideChecker(t)
	c.ProbeTimeout = 1500 * time.Millisecond // a new executable may be scanned by the OS first
	begin := time.Now()
	_, err := c.Probe(context.Background(), Location{Path: cli})
	if err == nil || time.Since(begin) > 5*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(begin))
	}
	for _, f := range []string{"leader", "child"} {
		if pid := readPid(t, filepath.Join(dir, f)); !processGone(pid) {
			t.Errorf("%s (pid %d) still alive", f, pid)
		}
	}
}

// Lesson 3: a grandchild that keeps stdout open must not hang the probe once
// the CLI itself has answered and exited.
func TestProbeGrandchildHoldingPipeDoesNotHang(t *testing.T) {
	dir := tempDir(t)
	cli := filepath.Join(dir, cliName)
	writeExec(t, cli, `#!/bin/sh
echo '4.5.6'
sleep 30 &
echo $! > '`+dir+`/child'
exit 0
`)
	begin := time.Now()
	v, err := overrideChecker(t).Probe(context.Background(), Location{Path: cli})
	if err != nil || v != "4.5.6" {
		t.Fatalf("version %q, err %v", v, err)
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Fatalf("took %s", d)
	}
	if pid := readPid(t, filepath.Join(dir, "child")); !processGone(pid) {
		t.Errorf("grandchild %d still alive", pid)
	}
}

// Lesson 4: a CLI found through the login shell may only run with the login
// PATH (its interpreter is installed by a version manager). The probe uses it.
func TestProbeUsesLoginPATH(t *testing.T) {
	ldir := tempDir(t)
	writeExec(t, filepath.Join(ldir, "agentd-fake-interp"), "#!/bin/sh\nexec /bin/sh \"$@\"\n")
	cli := filepath.Join(ldir, cliName)
	writeExec(t, cli, "#!/usr/bin/env agentd-fake-interp\necho 'fake 5.6.7'\n")
	sh := newFakeShell(t, ldir+":/usr/bin:/bin", "")
	c := &Checker{Resolver: newResolver(t, sh.path), ProbeTimeout: 5 * time.Second}

	rep := c.Check(context.Background(), Query{Name: cliName}, "5.0")
	if rep.Verdict != VerdictAvailable || rep.Version != "5.6.7" || rep.Location.Source != SourceLoginShell {
		t.Fatalf("report %+v", rep)
	}
	// Without the login PATH the interpreter is not found.
	loc := rep.Location
	loc.LoginPATH = ""
	if _, err := c.Probe(context.Background(), loc); err == nil {
		t.Fatal("probe without the login PATH succeeded: the test proves nothing")
	}
	_ = os.Remove(cli)
}
