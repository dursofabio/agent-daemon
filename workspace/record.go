//go:build unix

package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/dursofabio/agent-daemon/workspace/layout"
)

const recordName = "run.json"

// record is what a run folder remembers about its current worktree. It is
// written before the worktree is created and updated after injection, so a
// crash at any point leaves enough to finalize the worktree without the
// assignment.
type record struct {
	RunID    string `json:"run_id"`
	AgentID  string `json:"agent_id,omitempty"`
	Owner    string `json:"owner"`
	RepoKey  string `json:"repo_key"`
	RepoPath string `json:"repo_path"` // canonical top level once prepared
	Branch   string `json:"branch"`
	// WorktreeDir is the worktree root; Prefix is the subpath of the agent's
	// workdir inside it ("" for the root).
	WorktreeDir string `json:"worktree_dir"`
	Prefix      string `json:"prefix,omitempty"`
	Baseline    string `json:"baseline,omitempty"`
	// StartHead is the branch head when the run started: injected files that
	// appear on the branch after it were committed by the agent.
	StartHead string `json:"start_head,omitempty"`
	// Created lists the files the injector created (absent at StartHead),
	// worktree-root-relative and slash-separated.
	Created []string `json:"created,omitempty"`
	// Modified lists tracked files the injector changed (the brief file).
	Modified []string `json:"modified,omitempty"`
	// Briefs lists the brief files among Created and Modified (the target
	// when the brief file is a symlink): the agent's own content in them is
	// its work, only the daemon's block is kept off the branch.
	Briefs    []string  `json:"briefs,omitempty"`
	Finalized bool      `json:"finalized"`
	UpdatedAt time.Time `json:"updated_at"`
}

func recordPath(d layout.RunDir) string { return filepath.Join(d.StateDir(), recordName) }

// readRecord returns nil without error when there is no record.
func readRecord(d layout.RunDir) (*record, error) {
	data, err := os.ReadFile(recordPath(d))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r record
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("corrupt run record %s: %w", recordPath(d), err)
	}
	return &r, nil
}

func (m *Manager) saveRecord(d layout.RunDir, r *record) error {
	r.UpdatedAt = m.now().UTC()
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(d.StateDir(), 0o700); err != nil {
		return err
	}
	return layout.WriteFileAtomic(recordPath(d), data, 0o600)
}

// removeMCPFiles deletes the MCP config files (they carry the run token) of
// a run folder.
func removeMCPFiles(d layout.RunDir) {
	matches, _ := filepath.Glob(filepath.Join(d.StateDir(), "mcp-*.json"))
	for _, p := range matches {
		_ = os.Remove(p)
	}
}
