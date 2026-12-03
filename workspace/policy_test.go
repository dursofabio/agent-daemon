//go:build unix

package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/workspace/assets"
	"github.com/dursofabio/agent-daemon/workspace/layout"
	"github.com/dursofabio/agent-daemon/workspace/worktree"
)

// transientFetcher always fails with err.
type transientFetcher struct {
	err   error
	mu    sync.Mutex
	calls int
}

func (f *transientFetcher) Fetch(context.Context, string) (io.ReadCloser, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return nil, f.err
}

// clientTimeout is an HTTP client timeout: a net.Error that also wraps
// context.DeadlineExceeded.
type clientTimeout struct{}

func (clientTimeout) Error() string   { return "Client.Timeout exceeded" }
func (clientTimeout) Timeout() bool   { return true }
func (clientTimeout) Temporary() bool { return true }
func (clientTimeout) Unwrap() error   { return context.DeadlineExceeded }

func TestSkillOutageIsAssetUnavailable(t *testing.T) {
	t.Parallel()
	for name, ferr := range map[string]error{
		"server error":   fmt.Errorf("%w: HTTP 503", assets.ErrTransient),
		"client timeout": clientTimeout{},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			cfg := f.config()
			fetcher := &transientFetcher{err: ferr}
			cfg.Fetcher = fetcher
			cfg.SkillRetry = assets.Retry{Backoff: func(int) time.Duration { return 0 }}
			m, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, err = m.Prepare(bg, input(assignment()))
			if got := FailureReason(err); got != arp.FailAssetUnavailable {
				t.Fatalf("reason %q, err %v", got, err)
			}
			if fetcher.calls != assets.DefaultRetryAttempts {
				t.Fatalf("calls %d", fetcher.calls)
			}
			// Still an error of this package, but not reported as workspace_error,
			// and never mistaken for the caller's cancellation.
			if !errors.Is(err, ErrWorkspace) || IsWorkspaceError(err) || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("classification of %v", err)
			}
			es, _ := m.Layout().Entries()
			if len(es) != 1 {
				t.Fatalf("entries %v", es)
			}
			if live, _ := layout.Probe(es[0].Dir); live != layout.Dead {
				t.Fatal("lease not released")
			}
			if wts := git(t, f.repo, "worktree", "list", "--porcelain"); strings.Count(wts, "worktree ") != 1 {
				t.Fatalf("worktree not removed:\n%s", wts)
			}
		})
	}
}

func TestFailureReason(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.manager(t)
	a := assignment()
	a.Workspace.PrimaryRepo = "other"
	_, err := m.Prepare(bg, input(a))
	if FailureReason(err) != arp.FailWorkspaceError || !IsWorkspaceError(err) {
		t.Fatalf("unmapped repo: %v", err)
	}
	// A skill the server does not have (404) is permanent.
	a = assignment()
	a.Skills = []arp.Skill{{Name: "missing", SHA256: strings.Repeat("ab", 32)}}
	if _, err := m.Prepare(bg, input(a)); FailureReason(err) != arp.FailWorkspaceError {
		t.Fatalf("missing skill: %v", err)
	}
	for _, e := range []error{nil, wrap("prepare", context.Canceled), errors.New("not ours")} {
		if r := FailureReason(e); r != "" {
			t.Fatalf("FailureReason(%v) = %q", e, r)
		}
	}
	if _, err := m.Prepare(bg, input(assignment(withAgent("")))); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty agent id: %v", err)
	}
}

// Two agents on the same subject get their own folders and run at the same
// time; each folder keeps its path when the subject is renamed.
func TestTwoAgentsOnSameSubject(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := f.config()
	cfg.LeaseWait = 50 * time.Millisecond // a shared folder would fail fast with ErrFolderBusy
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	agents := []string{"01936f4e-0000-7000-8000-00000000a001", "01936f4e-0000-7000-8000-00000000a002"}
	runs := make([]*Run, len(agents))
	errs := make([]error, len(agents))
	var wg sync.WaitGroup
	for i, ag := range agents {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := assignment(withAgent(ag), withRun(fmt.Sprintf("01936f4e-0000-7000-8000-00000000b00%d", i)))
			a.Workspace.Branch.Name = fmt.Sprintf("agent/claude/ACME-42-%d", i)
			runs[i], errs[i] = m.Prepare(bg, input(a))
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("agent %d: %v", i, err)
		}
	}
	if runs[0].Dir == runs[1].Dir {
		t.Fatal("agents share a run folder")
	}
	for i, r := range runs {
		want := fmt.Sprintf("ACME-42-bbbbcccc-0000a00%d", i+1) // <key>-<subject tail>-<agent tail>
		if base := filepath.Base(r.Dir.Path); base != want {
			t.Fatalf("folder %q, want %q", base, want)
		}
		if _, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true}); err != nil {
			t.Fatal(err)
		}
	}

	// The subject is renamed: each agent comes back to its own folder.
	renamed := func(a *arp.RunAssignment) { k := "NEW-7"; a.Run.Subject.Key = &k }
	for i, ag := range agents {
		a := assignment(withAgent(ag), withRun(fmt.Sprintf("01936f4e-0000-7000-8000-00000000c00%d", i)), renamed, withContinue)
		a.Workspace.Branch.Name = fmt.Sprintf("agent/claude/ACME-42-%d", i)
		r := mustPrepare(t, m, a)
		if r.Dir != runs[i].Dir || !r.Reused {
			t.Fatalf("agent %d moved: %s → %s", i, runs[i].Dir.Path, r.Dir.Path)
		}
		if _, err := r.Finalize(bg, FinalizeOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// A third agent arriving after the rename uses the new key.
	r := mustPrepare(t, m, assignment(withAgent("01936f4e-0000-7000-8000-00000000a003"), renamed,
		withRun("01936f4e-0000-7000-8000-00000000c009")))
	if base := filepath.Base(r.Dir.Path); !strings.HasPrefix(base, "NEW-7-") {
		t.Fatalf("folder %q", base)
	}
	if _, err := r.Finalize(bg, FinalizeOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestOutcomeReportsSecretsAndLimits(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := f.config()
	cfg.MaxUntrackedFiles = 3
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := mustPrepare(t, m, assignment())
	write(t, filepath.Join(r.Workdir, "a.txt"), "agent\n")
	write(t, filepath.Join(r.Workdir, ".env.local"), "TOKEN=x\n")
	out, err := r.Finalize(bg, FinalizeOptions{AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Secrets, []string{".env.local"}) || out.AutoCommit == "" || out.LeftoversRef == "" || out.OverLimit {
		t.Fatalf("%+v", out)
	}
	if slices.Contains(treeFiles(t, f.repo, out.Head), ".env.local") {
		t.Fatal("secret committed on the branch")
	}
	if git(t, f.repo, "show", out.LeftoversRef+":.env.local") != "TOKEN=x" {
		t.Fatal("secret not kept in the leftovers ref")
	}

	a := assignment(withRun("01936f4e-0000-7000-8000-000000000002"), withContinue)
	r2 := mustPrepare(t, m, a)
	for i := range 4 {
		write(t, filepath.Join(r2.Workdir, fmt.Sprintf("gen/%d.txt", i)), "x\n")
	}
	out2, err := r2.Finalize(bg, FinalizeOptions{AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	if !out2.OverLimit || out2.OverLimitReason == "" || out2.AutoCommit != "" || out2.Head != out.Head || out2.LeftoversRef == "" {
		t.Fatalf("%+v", out2)
	}
	if git(t, f.repo, "show", out2.LeftoversRef+":gen/3.txt") != "x" {
		t.Fatal("over-limit changes not in the leftovers ref")
	}
}

func TestSnapshotSecretIsWorkspaceError(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, filepath.Join(f.repo, "id_ed25519"), "key\n")
	_, err := f.manager(t).Prepare(bg, input(assignment()))
	if !errors.Is(err, worktree.ErrSnapshotSecret) || FailureReason(err) != arp.FailWorkspaceError {
		t.Fatalf("err %v", err)
	}
	if _, err := New(Config{Root: f.runs, DaemonID: daemonID, SecretPatterns: []string{"[bad"}}); err == nil {
		t.Fatal("malformed secret pattern accepted")
	}
}
