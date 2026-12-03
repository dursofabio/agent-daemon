//go:build unix

// Package workspace composes the workspace libraries (layout, worktree,
// inject, assets, gc) into the lifecycle of a run's working directory
// (architecture §4, ARP §6.5, mode local_worktree):
//
//	Startup  → crash recovery, before anything else
//	Prepare  → run folder + lease, linked worktree of the user's checkout,
//	           brief, skills, MCP config; returns what the driver needs
//	Finalize → on every exit: injected files out, uncommitted work saved,
//	           injected files the agent committed removed from the branch,
//	           lease released; returns the branch to report
//	GC       → periodic cleanup of finished run folders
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

	"github.com/dursofabio/agent-daemon/workspace/assets"
	"github.com/dursofabio/agent-daemon/workspace/gitx"
	"github.com/dursofabio/agent-daemon/workspace/layout"
	"github.com/dursofabio/agent-daemon/workspace/worktree"
)

// ErrWorkspace is matched (errors.Is) by every error of Prepare and Finalize
// except context cancellation. It maps to failure_reason workspace_error.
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
	// ErrFolderBusy: the subject's run folder is held by another live run
	// (e.g. another agent working on the same subject).
	ErrFolderBusy error = &kind{"run folder busy"}
	// ErrInvalid: the assignment is missing a field the workspace needs.
	ErrInvalid error = &kind{"invalid assignment"}
)

// IsWorkspaceError reports whether err should be reported as
// failure_reason workspace_error (arp.FailWorkspaceError).
func IsWorkspaceError(err error) bool {
	return err != nil && errors.Is(err, ErrWorkspace)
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
	// Repos maps repos[].key to the developer's local checkout. It belongs
	// to the daemon configuration, never to the server.
	Repos map[string]string
	// DaemonID is recorded as the owner of run folders.
	DaemonID string
	// ProviderHomeEnv maps a provider to the variable pointing at its
	// private home inside the run folder. Default: codex → CODEX_HOME.
	// Providers without an entry keep the user's own configuration.
	ProviderHomeEnv map[string]string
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
	if m.cfg.ProviderHomeEnv == nil {
		m.cfg.ProviderHomeEnv = map[string]string{"codex": "CODEX_HOME"}
	}
	l, err := layout.New(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}
	l.SetClock(m.now)
	m.layout = l
	m.wt = worktree.New(worktree.Config{Git: m.git, Identity: m.id})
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
