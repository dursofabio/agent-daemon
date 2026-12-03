//go:build unix

// Package workspace composes the workspace libraries (layout, worktree,
// inject, assets, gc) into the lifecycle of a run's working directory
// (architecture §4, ARP §6.5, mode local_worktree):
//
//	Startup  → crash recovery, before anything else
//	Prepare  → run folder + lease, linked worktree of the user's checkout,
//	           brief, skills, MCP config, private TMPDIR; returns what the
//	           driver needs
//	Finalize → on every exit: injected files out, uncommitted work saved,
//	           injected files the agent committed removed from the branch,
//	           lease released; returns the branch to report. Report it as
//	           work only if Outcome.Deliverable(); with Outcome.BaselineLost
//	           fail the run with Outcome.BaselineErr() (workspace_error)
//	GC       → periodic cleanup of finished run folders
//
// Each agent working on a subject has its own run folder (layout key: scope,
// subject, agent), so two agents on the same subject run side by side.
//
// In local mode a new branch starts from a snapshot of the developer's
// current state (staged, unstaged and untracked files, minus ignored ones),
// not from repos[].base_ref: base_ref is used only when the daemon opts in
// with PrepareInput.FromBaseRef. Untracked files that look like secrets stop
// the snapshot (worktree.ErrSnapshotSecret).
//
// Every run folder keeps a small record (<state>/run.json) with what the
// later steps need without the assignment: the repository, the branch, the
// head at the start of the run and the files the injector created.
package workspace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/workspace/assets"
	"github.com/dursofabio/agent-daemon/workspace/gitx"
	"github.com/dursofabio/agent-daemon/workspace/layout"
	"github.com/dursofabio/agent-daemon/workspace/worktree"
)

// ErrWorkspace is matched (errors.Is) by every error of Prepare and Finalize
// except context cancellation. Use FailureReason to pick the failure_reason:
// most map to workspace_error, skills that could not be downloaded because of
// transient failures (assets.ErrUnavailable) to asset_unavailable.
var ErrWorkspace = worktree.ErrWorkspace

// kind is a sentinel of this package that also matches ErrWorkspace.
type kind struct{ msg string }

func (k *kind) Error() string { return k.msg }
func (k *kind) Unwrap() error { return ErrWorkspace }

var (
	// ErrRepoNotMapped: workspace.primary_repo has no local path in the
	// daemon configuration (ARP §6.5: fail with workspace_error).
	ErrRepoNotMapped error = &kind{"repository not mapped to a local path"}
	// ErrUnsupported: a workspace mode, or an MCP config format for the
	// provider, that this daemon does not implement.
	ErrUnsupported error = &kind{"unsupported workspace request"}
	// ErrFolderBusy: the agent's run folder for the subject is held by
	// another live run of the same agent (other agents have their own).
	ErrFolderBusy error = &kind{"run folder busy"}
	// ErrInvalid: the assignment is missing a field the workspace needs.
	ErrInvalid error = &kind{"invalid assignment"}
	// ErrBaselineLost: the branch was rewritten away from its baseline; see
	// Outcome.BaselineLost and Outcome.BaselineErr.
	ErrBaselineLost = worktree.ErrBaselineLost
)

// IsWorkspaceError reports whether err should be reported as
// failure_reason workspace_error (arp.FailWorkspaceError). It is false for
// asset_unavailable errors, which still match ErrWorkspace: it is
// FailureReason(err) == arp.FailWorkspaceError.
func IsWorkspaceError(err error) bool {
	return FailureReason(err) == arp.FailWorkspaceError
}

// FailureReason maps an error of this package to the failure_reason to
// report (ARP §5): arp.FailAssetUnavailable when skills could not be
// downloaded because of transient failures after the internal retries
// (retryable, does not poison the session), arp.FailWorkspaceError for every
// other workspace error. It returns "" for nil, for context cancellation and
// for errors that do not come from this package.
func FailureReason(err error) arp.FailureReason {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, assets.ErrUnavailable):
		return arp.FailAssetUnavailable
	case errors.Is(err, ErrWorkspace):
		return arp.FailWorkspaceError
	default:
		return ""
	}
}

// Error wraps a failure of this package with the operation it concerns.
type Error struct {
	Op  string
	Err error
}

func (e *Error) Error() string { return "workspace " + e.Op + ": " + e.Err.Error() }

func (e *Error) Unwrap() []error {
	if errors.Is(e.Err, context.Canceled) || errors.Is(e.Err, context.DeadlineExceeded) {
		return []error{e.Err}
	}
	return []error{e.Err, ErrWorkspace}
}

func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	return &Error{Op: op, Err: err}
}

// Defaults.
const (
	// DefaultLeaseWait bounds how long Prepare waits for a busy run folder.
	DefaultLeaseWait = 5 * time.Second
	// CleanupTimeout bounds the cleanup steps (withdraw, scrub, remove) that
	// run detached from the caller's context.
	CleanupTimeout = 2 * time.Minute
	// RunTokenEnv is the variable carrying the run token to the agent.
	RunTokenEnv = "ARP_RUN_TOKEN"
)

// Config configures a Manager.
type Config struct {
	// Root is the layout root holding the run folders (absolute).
	Root string
	// Git runs git; default gitx.New(gitx.Options{}).
	Git *gitx.Git
	// Identity signs internal commits (snapshot, auto-commit, cleanup).
	Identity worktree.Identity
	// SkillCacheDir and Fetcher serve skills by digest. Without a Fetcher,
	// an assignment with skills fails.
	SkillCacheDir string
	Fetcher       assets.Fetcher
	SkillLimits   assets.Limits // default assets.DefaultLimits
	// SkillRetry retries transient skill download failures; zero fields
	// take the assets defaults (3 attempts, short backoff with jitter).
	SkillRetry assets.Retry
	// MaxUntrackedFiles and MaxUntrackedBytes bound the snapshot of the
	// developer's untracked files and what Finalize auto-commits; default
	// worktree.DefaultMaxUntrackedFiles/Bytes.
	MaxUntrackedFiles int
	MaxUntrackedBytes int64
	// SecretPatterns is the secret denylist of snapshot and finalize: nil
	// means worktree.DefaultSecretPatterns(), an empty slice disables it.
	SecretPatterns []string
	// Repos maps repos[].key to the developer's local checkout. It belongs
	// to the daemon configuration, never to the server.
	Repos map[string]string
	// DaemonID is recorded as the owner of run folders.
	DaemonID string
	// ProviderHomeEnv maps a provider to the variable pointing at its
	// private home inside the run folder. Default: codex → CODEX_HOME.
	// Providers without an entry keep the user's own configuration.
	ProviderHomeEnv map[string]string
	// TempRoot is where the per-run temporary directories (Run.TempDir) are
	// created; default layout.ShortTempBase(), short enough for Unix socket
	// paths (lesson 20).
	TempRoot string
	// LeaseWait bounds the wait for a busy run folder; default DefaultLeaseWait.
	LeaseWait time.Duration
	Logger    *slog.Logger
	Now       func() time.Time // default time.Now
}

// Manager prepares, finalizes, recovers and collects run workspaces.
type Manager struct {
	cfg    Config
	git    *gitx.Git
	layout *layout.Layout
	wt     *worktree.Manager
	cache  *assets.Cache
	log    *slog.Logger
	now    func() time.Time
	id     worktree.Identity
	// tempRoot is the canonical Config.TempRoot.
	tempRoot string
}

// New builds a Manager. It creates the layout root and the skill cache dir.
func New(cfg Config) (*Manager, error) {
	if cfg.DaemonID == "" {
		return nil, errors.New("workspace: DaemonID is required")
	}
	m := &Manager{cfg: cfg, git: cfg.Git, log: cfg.Logger, now: cfg.Now, id: cfg.Identity}
	if m.git == nil {
		m.git = gitx.New(gitx.Options{})
	}
	if m.log == nil {
		m.log = slog.New(slog.DiscardHandler)
	}
	if m.now == nil {
		m.now = time.Now
	}
	if m.id.Name == "" {
		m.id.Name = "agentd"
	}
	if m.id.Email == "" {
		m.id.Email = "agentd@localhost"
	}
	if m.cfg.LeaseWait <= 0 {
		m.cfg.LeaseWait = DefaultLeaseWait
	}
	if err := worktree.CheckSecretPatterns(cfg.SecretPatterns); err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}
	if m.cfg.ProviderHomeEnv == nil {
		m.cfg.ProviderHomeEnv = map[string]string{"codex": "CODEX_HOME"}
	}
	if m.tempRoot = cfg.TempRoot; m.tempRoot == "" {
		m.tempRoot = layout.ShortTempBase()
	}
	if !filepath.IsAbs(m.tempRoot) {
		return nil, fmt.Errorf("workspace: TempRoot %q is not absolute", m.tempRoot)
	}
	if c, err := filepath.EvalSymlinks(m.tempRoot); err == nil {
		m.tempRoot = c
	}
	l, err := layout.New(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}
	l.SetClock(m.now)
	m.layout = l
	m.wt = worktree.New(worktree.Config{
		Git: m.git, Identity: m.id, SecretPatterns: cfg.SecretPatterns,
		MaxUntrackedFiles: cfg.MaxUntrackedFiles, MaxUntrackedBytes: cfg.MaxUntrackedBytes,
	})
	if cfg.Fetcher != nil {
		if cfg.SkillCacheDir == "" {
			cfg.SkillCacheDir = filepath.Join(l.Root(), ".skills")
		}
		lim := cfg.SkillLimits
		if lim == (assets.Limits{}) {
			lim = assets.DefaultLimits
		}
		if m.cache, err = assets.NewCache(cfg.SkillCacheDir, cfg.Fetcher, lim); err != nil {
			return nil, fmt.Errorf("workspace: %w", err)
		}
		m.cache.SetRetry(cfg.SkillRetry)
	}
	return m, nil
}

// Layout exposes the run folder layout (read-only use).
func (m *Manager) Layout() *layout.Layout { return m.layout }

// detached returns a context that survives the caller's cancellation, for
// the steps that must run on every exit.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), CleanupTimeout)
}
