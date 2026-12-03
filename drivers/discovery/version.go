//go:build unix

package discovery

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Verdict is the state of a runtime after a check.
type Verdict string

const (
	// VerdictAvailable: found, the version probe answered, version not
	// below the minimum.
	VerdictAvailable Verdict = "available"
	// VerdictUnavailable: confirmed unusable; Reason says why.
	VerdictUnavailable Verdict = "unavailable"
	// VerdictUnknown: the last check failed, but not yet ConfirmAfter
	// times in a row. Keep whatever was reported before (Report.Version
	// holds the last good version, if any): a single flaky probe must not
	// disable a runtime.
	VerdictUnknown Verdict = "unknown"
	// VerdictNotInstalled: the command was not found anywhere. Such a
	// runtime is simply not reported.
	VerdictNotInstalled Verdict = "not_installed"
)

// Reason mirrors the ARP v1 runtime unavailable_reason enum (openapi.yaml,
// RuntimeReport.unavailable_reason), so the daemon can forward it unchanged.
type Reason string

const (
	ReasonNone                Reason = ""
	ReasonVersionBelowMinimum Reason = "version_below_minimum"
	ReasonCannotExecute       Reason = "cannot_execute"
	// ReasonNotAuthenticated needs a provider-specific login check: Checker
	// never produces it, it is here for drivers that do.
	ReasonNotAuthenticated Reason = "not_authenticated"
)

// Report is the outcome of Checker.Check.
type Report struct {
	Name     string
	Location Location
	// Version is the probed version; while Verdict is VerdictUnknown it is
	// the last good one (empty if none). Never treat an empty version as a
	// version change (lesson 28).
	Version string
	Verdict Verdict
	Reason  Reason
	// ConsecutiveFailures counts failed checks in a row (0 after a success).
	ConsecutiveFailures int
	// Err is the last failure, for logs.
	Err error
}

// Checker resolves a command, probes its version and turns the outcome into
// a verdict. Policy, kept simple on purpose:
//   - command not found (the login shell answered, and did not know it):
//     VerdictNotInstalled at once;
//   - probe ok: VerdictAvailable, or VerdictUnavailable with
//     ReasonVersionBelowMinimum when below the minimum; failures reset;
//   - anything else (invalid override, login shell or probe timeout, exit
//     code != 0, no version in the output) is a failure: VerdictUnknown
//     until ConfirmAfter consecutive failures, then VerdictUnavailable with
//     ReasonCannotExecute.
//
// The zero value is ready to use and safe for concurrent use.
type Checker struct {
	Resolver *Resolver // nil = DefaultResolver
	// ConfirmAfter is the number of consecutive failures that make a
	// runtime unavailable (default 3).
	ConfirmAfter int
	// ProbeTimeout bounds one `<bin> --version` (default 10s).
	ProbeTimeout time.Duration
	// VersionArgs default to ["--version"].
	VersionArgs []string

	mu    sync.Mutex
	state map[string]*checkState
}

type checkState struct {
	failures int
	lastGood string
}

func (c *Checker) resolver() *Resolver {
	if c.Resolver != nil {
		return c.Resolver
	}
	return DefaultResolver
}

// Check resolves q, probes the version and compares it with minVersion
// (empty = no minimum). Failures are counted per q.Name.
func (c *Checker) Check(ctx context.Context, q Query, minVersion string) Report {
	rep := Report{Name: q.Name}
	loc, err := c.resolver().Find(ctx, q)
	if errors.Is(err, ErrNotFound) {
		rep.Verdict, rep.Err = VerdictNotInstalled, err
		c.reset(q.Name, "")
		return rep
	}
	if err == nil {
		rep.Location = loc
		var v string
		v, err = c.Probe(ctx, loc)
		if err == nil {
			rep.Version = v
			c.reset(q.Name, v)
			rep.Verdict = VerdictAvailable
			if minVersion != "" {
				cmp, cerr := CompareVersions(v, minVersion)
				if cerr != nil {
					// A malformed minimum is a programming error: say so, but
					// do not block the runtime over it.
					rep.Err = cerr
				} else if cmp < 0 {
					rep.Verdict, rep.Reason = VerdictUnavailable, ReasonVersionBelowMinimum
				}
			}
			return rep
		}
	}
	rep.Err = err
	rep.ConsecutiveFailures, rep.Version = c.fail(q.Name)
	if rep.ConsecutiveFailures >= c.confirmAfter() {
		rep.Verdict, rep.Reason = VerdictUnavailable, ReasonCannotExecute
	} else {
		rep.Verdict = VerdictUnknown
	}
	return rep
}

func (c *Checker) confirmAfter() int {
	if c.ConfirmAfter > 0 {
		return c.ConfirmAfter
	}
	return 3
}

func (c *Checker) reset(name, version string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == nil {
		c.state = map[string]*checkState{}
	}
	c.state[name] = &checkState{lastGood: version}
}

func (c *Checker) fail(name string) (int, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == nil {
		c.state = map[string]*checkState{}
	}
	st := c.state[name]
	if st == nil {
		st = &checkState{}
		c.state[name] = st
	}
	st.failures++
	return st.failures, st.lastGood
}

// Probe runs `<bin> --version` through drivers/process with a timeout, the
// login PATH when the binary was found through the login shell, stdout
// capped and grandchildren unable to hold it open (lesson 3), and returns
// the parsed version.
func (c *Checker) Probe(ctx context.Context, loc Location) (string, error) {
	r := c.resolver()
	env := r.environ()
	timeout := c.ProbeTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	args := c.VersionArgs
	if len(args) == 0 {
		args = []string{"--version"}
	}
	set := map[string]string{}
	if loc.LoginPATH != "" {
		set["PATH"] = loc.LoginPATH
	}
	res, err := run(ctx, runSpec{
		path:    loc.Path,
		args:    args,
		dir:     workDir(getenv(env, "HOME")),
		env:     childEnv(env, set),
		timeout: timeout,
		grace:   r.grace(),
		maxOut:  64 << 10,
	})
	if err != nil {
		return "", fmt.Errorf("discovery: probe %s: %w", loc.Path, err)
	}
	if res.timedOut {
		return "", fmt.Errorf("discovery: probe %s: timed out after %s", loc.Path, timeout)
	}
	if res.exitCode != 0 {
		return "", fmt.Errorf("discovery: probe %s: exit code %d: %s", loc.Path, res.exitCode, strings.TrimSpace(res.stderr))
	}
	v, ok := ParseVersion(res.stdout)
	if !ok {
		return "", fmt.Errorf("discovery: probe %s: no version in %q", loc.Path, truncate(res.stdout, 200))
	}
	return v, nil
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// versionRe matches a dotted numeric version with at least two parts,
// optionally prefixed by "v" and followed by a pre-release or build suffix.
var versionRe = regexp.MustCompile(`(?:^|[^0-9A-Za-z.])v?(\d+(?:\.\d+)+)((?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?)`)

// ParseVersion extracts the first semver-like version from a --version
// output, e.g. "2.1.332 (Claude Code)" -> "2.1.332", "tool v1.2.3-beta.1"
// -> "1.2.3-beta.1".
func ParseVersion(out string) (string, bool) {
	m := versionRe.FindStringSubmatch(out)
	if m == nil {
		return "", false
	}
	return m[1] + m[2], true
}

var coreRe = regexp.MustCompile(`^v?(\d+(?:\.\d+)*)`)

// CompareVersions compares the numeric dotted cores of a and b ("1.2" ==
// "1.2.0"); a pre-release or build suffix is ignored. Numbers of any size
// are compared exactly. Returns -1, 0 or +1.
func CompareVersions(a, b string) (int, error) {
	pa, err := versionCore(a)
	if err != nil {
		return 0, err
	}
	pb, err := versionCore(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < max(len(pa), len(pb)); i++ {
		x, y := "0", "0"
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if c := compareDigits(x, y); c != 0 {
			return c, nil
		}
	}
	return 0, nil
}

func versionCore(v string) ([]string, error) {
	m := coreRe.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return nil, fmt.Errorf("discovery: invalid version %q", v)
	}
	return strings.Split(m[1], "."), nil
}

// compareDigits compares two decimal strings without converting them.
func compareDigits(x, y string) int {
	x, y = strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")
	switch {
	case len(x) != len(y):
		if len(x) < len(y) {
			return -1
		}
		return 1
	case x < y:
		return -1
	case x > y:
		return 1
	}
	return 0
}
