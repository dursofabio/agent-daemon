//go:build unix

package workspace

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/drivers"
	"github.com/dursofabio/agent-daemon/workspace/assets"
	"github.com/dursofabio/agent-daemon/workspace/gitx"
	"github.com/dursofabio/agent-daemon/workspace/inject"
	"github.com/dursofabio/agent-daemon/workspace/layout"
	"github.com/dursofabio/agent-daemon/workspace/worktree"
)

// PrepareInput is one run to prepare.
type PrepareInput struct {
	Assignment *arp.RunAssignment
	// Scope is the server-side container of the subject (the RunAssignment
	// does not carry it).
	Scope layout.Scope
	// BriefFile is the provider's brief file (drivers.Caps.BriefFile),
	// relative to the workdir. Required when the assignment has a brief.
	BriefFile string
	// SkillsDir is the provider's native skills directory relative to the
	// workdir (e.g. assets.ClaudeSkillsDir). Required when there are skills.
	SkillsDir string
	// Owner identifies who may continue the branch; default
	// "<DaemonID>/<agent.id>".
	Owner string
	// FromBaseRef starts a new branch from repos[].base_ref instead of a
	// snapshot of the developer's current state. Off by default: in local
	// mode base_ref is ignored unless the daemon opts in here.
	FromBaseRef bool
}

// Run is a prepared workspace. Call Finalize on every exit.
type Run struct {
	// Dir is the run folder.
	Dir layout.RunDir
	// Workdir is where the agent runs (worktree root + subpath).
	Workdir string
	// MCPConfigFile is the provider's MCP config (mode 0600, outside the
	// workdir); "" when the assignment has no MCP servers.
	MCPConfigFile string
	// Env holds the variables the workspace gives the agent: the run token
	// (RunTokenEnv), the private temporary directory (TMPDIR, TMP, TEMP)
	// and, for some providers, their private home.
	Env map[string]string
	// TempDir is the run's private temporary directory (0700) under a short
	// base (Config.TempRoot), removed by Finalize.
	TempDir string
	// Branch is the branch to report in complete/fail/cancel-ack.
	Branch string
	// Baseline and StartHead: the agent's work in this run is
	// StartHead..Branch, the work on the branch overall Baseline..Branch.
	Baseline, StartHead string
	Adopted, Reused     bool

	m     *Manager
	runID string
	lease *layout.Lease
	inj   *inject.Injector
	rec   *record

	mu      sync.Mutex
	done    bool
	outcome *Outcome
	err     error
}

// Apply copies the workspace's part of a driver RunSpec: workdir, MCP config
// file and environment. The workspace variables win over spec.Env.
func (r *Run) Apply(spec *drivers.RunSpec) {
	spec.Workdir = r.Workdir
	spec.MCPConfigFile = r.MCPConfigFile
	if spec.MCPConfigFile != "" {
		spec.MCPConfig = nil
	}
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	maps.Copy(spec.Env, r.Env)
}

// Prepare builds the workspace of one run: the agent's run folder for the
// subject and its lease, a linked worktree of the mapped local checkout, the brief, the
// skills and the MCP config. On failure everything done so far is undone.
// Errors other than context cancellation match ErrWorkspace.
func (m *Manager) Prepare(ctx context.Context, in PrepareInput) (*Run, error) {
	r, err := m.prepare(ctx, in)
	if err != nil {
		return nil, wrap("prepare", err)
	}
	return r, nil
}

func (m *Manager) prepare(ctx context.Context, in PrepareInput) (_ *Run, err error) {
	a := in.Assignment
	if a == nil {
		return nil, fmt.Errorf("%w: no assignment", ErrInvalid)
	}
	ws := a.Workspace
	if ws.Mode != arp.ModeLocalWorktree {
		return nil, fmt.Errorf("%w: workspace mode %q", ErrUnsupported, ws.Mode)
	}
	if a.Run.ID == "" || ws.Branch.Name == "" || a.Agent.ID == "" {
		return nil, fmt.Errorf("%w: run id, agent id and branch name are required", ErrInvalid)
	}
	// The mapping is a pure lookup: checked before anything is created.
	repoPath := m.cfg.Repos[ws.PrimaryRepo]
	if repoPath == "" {
		return nil, fmt.Errorf("%w: %q (link it to a local checkout in the daemon configuration)", ErrRepoNotMapped, ws.PrimaryRepo)
	}
	var baseRef string
	for _, r := range ws.Repos {
		if r.Key == ws.PrimaryRepo && r.BaseRef != nil {
			baseRef = *r.BaseRef
		}
	}
	var subpath string
	if ws.Subpath != nil {
		subpath = *ws.Subpath
	}
	owner := in.Owner
	if owner == "" {
		owner = m.cfg.DaemonID + "/" + a.Agent.ID
	}
	sub := layout.Subject{Type: a.Run.Subject.Type, ID: a.Run.Subject.ID}
	if a.Run.Subject.Key != nil {
		sub.Key = *a.Run.Subject.Key
	}

	lease, err := m.acquire(ctx, in.Scope, sub, a.Agent.ID, a.Run.ID)
	if err != nil {
		return nil, err
	}
	run := &Run{Dir: lease.Dir(), Branch: ws.Branch.Name, m: m, runID: a.Run.ID, lease: lease}
	var prepared *worktree.Prepared
	defer func() {
		if err != nil {
			if uerr := run.unwind(ctx, prepared); uerr != nil {
				m.log.Warn("workspace: unwind after failed prepare", "run_id", a.Run.ID, "err", uerr)
				err = errors.Join(err, uerr)
			}
		}
	}()
	dir := run.Dir

	// Whatever a previous run left in this folder comes out first.
	if err := inject.Recover(ctx, dir.StateDir(), m.git); err != nil {
		return nil, err
	}
	removeMCPFiles(dir)
	prev, err := readRecord(dir)
	if err != nil {
		return nil, err
	}
	if prev != nil {
		if err := m.recycle(ctx, dir, prev, ws.Branch); err != nil {
			return nil, err
		}
	}

	run.rec = &record{
		RunID: a.Run.ID, AgentID: a.Agent.ID, Owner: owner, RepoKey: ws.PrimaryRepo, RepoPath: repoPath,
		Branch: ws.Branch.Name, WorktreeDir: dir.Workdir(),
	}
	if err := m.saveRecord(dir, run.rec); err != nil {
		return nil, err
	}

	prepared, err = m.wt.Prepare(ctx, worktree.PrepareRequest{
		RepoPath: repoPath, Dir: dir.Workdir(), Branch: ws.Branch.Name, Continue: ws.Branch.Continue,
		Owner: owner, BaseRef: baseRef, FromBaseRef: in.FromBaseRef, Subpath: subpath,
	})
	if err != nil {
		return nil, err
	}
	p := prepared
	run.Workdir, run.Baseline, run.StartHead = p.Workdir, p.Baseline, p.Head
	run.Adopted, run.Reused = p.Adopted, p.Reused
	prefix, err := filepath.Rel(p.Dir, p.Workdir)
	if err != nil {
		return nil, err
	}
	if prefix == "." {
		prefix = ""
	}
	run.rec.RepoPath, run.rec.WorktreeDir, run.rec.Prefix = p.RepoTop, p.Dir, filepath.ToSlash(prefix)
	run.rec.Baseline, run.rec.StartHead = p.Baseline, p.Head
	if err := m.saveRecord(dir, run.rec); err != nil {
		return nil, err
	}

	// Rooted at the worktree: a symlinked brief file may point anywhere in
	// it, and the injector's paths are worktree-root-relative.
	if run.inj, err = inject.Open(ctx, p.Workdir, dir.StateDir(), m.git, inject.WithRoot(p.Dir)); err != nil {
		return nil, err
	}
	if a.Brief.Content != "" {
		if in.BriefFile == "" {
			return nil, fmt.Errorf("%w: provider %q has no brief file", ErrUnsupported, a.Agent.Provider)
		}
		if err := run.inj.InjectBrief(ctx, in.BriefFile, a.Brief); err != nil {
			return nil, err
		}
	}
	if len(a.Skills) > 0 {
		if m.cache == nil || in.SkillsDir == "" {
			return nil, fmt.Errorf("%w: skills requested but no skill fetcher or skills dir for provider %q", ErrUnsupported, a.Agent.Provider)
		}
		if _, err := m.cache.InstallSkills(ctx, run.inj, p.Workdir, in.SkillsDir, a.Skills); err != nil {
			return nil, err
		}
	}
	if run.rec.Created, run.rec.Modified, err = m.classify(ctx, p, run.inj.Paths()); err != nil {
		return nil, err
	}
	run.rec.Briefs = run.inj.Briefs()
	if err := m.saveRecord(dir, run.rec); err != nil {
		return nil, err
	}

	if len(a.MCPServers) > 0 {
		data, err := mcpConfig(a.Agent.Provider, a.MCPServers, a.RunToken.Value)
		if err != nil {
			return nil, err
		}
		if run.MCPConfigFile, err = assets.WriteMCPConfig(dir.StateDir(), a.Agent.Provider, data); err != nil {
			return nil, err
		}
	}

	if err := m.removeTempDirs(dir); err != nil {
		m.log.Warn("workspace: removing old temporary directories", "dir", dir.Path, "err", err)
	}
	if run.TempDir, err = m.makeTempDir(dir); err != nil {
		return nil, err
	}

	run.Env = map[string]string{"TMPDIR": run.TempDir, "TMP": run.TempDir, "TEMP": run.TempDir}
	if a.RunToken.Value != "" {
		run.Env[RunTokenEnv] = a.RunToken.Value
	}
	if name := m.cfg.ProviderHomeEnv[a.Agent.Provider]; name != "" {
		home := dir.ProviderHome(a.Agent.Provider)
		if err := os.MkdirAll(home, 0o700); err != nil {
			return nil, err
		}
		run.Env[name] = home
	}
	m.log.Info("workspace: prepared", "run_id", a.Run.ID, "dir", dir.Path, "branch", run.Branch,
		"adopted", run.Adopted, "reused", run.Reused)
	return run, nil
}

func mcpConfig(provider string, servers []arp.MCPServer, token string) ([]byte, error) {
	switch provider {
	case "claude":
		return assets.ClaudeMCPConfig(servers, token)
	default:
		return nil, fmt.Errorf("%w: MCP config for provider %q", ErrUnsupported, provider)
	}
}

// acquire resolves the agent's frozen run folder for the subject and takes
// its lease, waiting a little for a busy folder and resolving again when GC
// moved it.
func (m *Manager) acquire(ctx context.Context, scope layout.Scope, sub layout.Subject, agentID, runID string) (*layout.Lease, error) {
	deadline := time.Now().Add(m.cfg.LeaseWait)
	for {
		e, err := m.layout.Resolve(scope, sub, agentID)
		if err != nil {
			return nil, err
		}
		lease, err := m.layout.Acquire(e.Dir, layout.Owner{DaemonID: m.cfg.DaemonID, RunID: runID})
		switch {
		case err == nil:
			return lease, nil
		case errors.Is(err, layout.ErrMoved):
			continue
		case errors.Is(err, layout.ErrBusy):
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("%w: %s", ErrFolderBusy, e.Dir.Path)
			}
		default:
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// recycle deals with the worktree a previous run left in the folder: it is
// finalized into leftovers if that never happened (crash), and removed
// unless this run continues the same branch in it, after a last pass into
// leftovers (files written there after its finalize). Its work stays on its
// branch and under the hidden leftovers refs.
func (m *Manager) recycle(ctx context.Context, dir layout.RunDir, prev *record, br arp.Branch) error {
	keep := br.Continue && prev.Branch == br.Name
	if !prev.Finalized || (!keep && isWorktree(prev.WorktreeDir)) {
		if err := m.settle(ctx, dir, prev, "recycled"); err != nil {
			return err
		}
	}
	if keep || !isWorktree(prev.WorktreeDir) {
		return nil
	}
	m.log.Info("workspace: removing the previous worktree of the folder", "dir", prev.WorktreeDir, "branch", prev.Branch)
	return m.wt.Remove(ctx, prev.RepoPath, prev.WorktreeDir)
}

// isWorktree reports whether dir looks like a linked worktree (.git file).
func isWorktree(dir string) bool {
	fi, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil && fi.Mode().IsRegular()
}

// classify splits the injected files (worktree-root-relative, as the
// injector reports them) into those created by the injector (absent at the
// start head) and the tracked ones it modified. Directories are skipped
// (excluding a directory would also exclude the agent's own files in it).
func (m *Manager) classify(ctx context.Context, p *worktree.Prepared, paths []string) (created, modified []string, err error) {
	var files []string
	for _, rel := range paths {
		fi, err := os.Lstat(filepath.Join(p.Dir, filepath.FromSlash(rel)))
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		files = append(files, rel)
	}
	if len(files) == 0 {
		return nil, nil, nil
	}
	present, err := m.lsTree(ctx, p.Dir, p.Head, files)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range files {
		if _, ok := present[f]; ok {
			modified = append(modified, f)
		} else {
			created = append(created, f)
		}
	}
	return created, modified, nil
}

// treeEntry is a file of a commit.
type treeEntry struct{ mode, oid string }

// lsTree returns the entries of commit among paths (root-relative).
func (m *Manager) lsTree(ctx context.Context, dir, commit string, paths []string) (map[string]treeEntry, error) {
	out := map[string]treeEntry{}
	if commit == "" || len(paths) == 0 {
		return out, nil
	}
	args := append([]string{"ls-tree", "-r", "-z", "--full-tree", "--end-of-options", commit, "--"}, paths...)
	raw, err := m.git.Exec(ctx, gitx.Cmd{Dir: dir, Env: []string{"GIT_LITERAL_PATHSPECS=1"}, Args: args})
	if err != nil {
		return nil, err
	}
	for _, rec := range gitx.SplitZ(raw) {
		meta, name, ok := cutTab(rec)
		if !ok {
			continue
		}
		var mode, typ, oid string
		if _, err := fmt.Sscan(meta, &mode, &typ, &oid); err != nil || typ != "blob" {
			continue
		}
		out[name] = treeEntry{mode: mode, oid: oid}
	}
	return out, nil
}

func cutTab(s string) (string, string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == '\t' {
			return s[:i], s[i+1:], true
		}
	}
	return "", "", false
}

// unwind undoes a failed Prepare: injected files out, a worktree created by
// this call removed (no agent ran in it), lease released.
func (r *Run) unwind(ctx context.Context, p *worktree.Prepared) error {
	ctx, cancel := detached(ctx)
	defer cancel()
	var errs []error
	if r.inj != nil {
		if err := r.inj.Withdraw(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	removeMCPFiles(r.Dir)
	if err := r.m.removeTempDirs(r.Dir); err != nil {
		errs = append(errs, err)
	}
	if p != nil && !p.Reused {
		if err := r.m.wt.Remove(ctx, p.RepoTop, p.Dir); err != nil {
			errs = append(errs, err)
		}
	}
	if r.rec != nil && len(errs) == 0 {
		r.rec.Finalized = true
		if err := r.m.saveRecord(r.Dir, r.rec); err != nil {
			errs = append(errs, err)
		}
	}
	if err := r.lease.Release(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
