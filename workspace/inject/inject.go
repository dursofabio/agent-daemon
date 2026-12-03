// Package inject writes the daemon's files into a run's working directory
// (the brief block in CLAUDE.md / AGENTS.md, skills...) and takes them back
// out, restoring the user's bytes exactly.
//
// Every write is preceded by a durable manifest entry with a backup of the
// original bytes, so a crash at any point is undone by Recover at the next
// start. Restoring never reconstructs the original by stripping the block: it
// writes the backup back, so CRLF files and files without a final newline come
// back byte for byte.
//
// Keeping injected files out of commits:
//   - files that already existed (tracked in a linked worktree) get
//     skip-worktree while they are modified, so neither the agent's
//     "git add -A" nor the finalize auto-commit picks them up (lesson 17:
//     info/exclude belongs to the user, never touch it);
//   - files the injector created have no index entry, so skip-worktree cannot
//     hide them: the integration MUST call Withdraw before the finalize
//     auto-commit, which deletes them (and the directories it created).
//     Paths lists them, so finalize can also check that the agent did not
//     commit one of them itself during the run.
package inject

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/workspace/layout"
)

// Markers delimiting the daemon's block in a brief file. They are fixed: the
// block must be byte-identical across runs (prompt cache), so it never carries
// timestamps or run ids.
const (
	BeginMarker = "<!-- agentd:brief:begin (managed by agentd, do not edit) -->"
	EndMarker   = "<!-- agentd:brief:end -->"
)

// IndexFlagger toggles skip-worktree on paths of a git working tree. It is
// implemented by the git package; dir is the working tree, paths are relative
// to it. Implementations must accept paths that are not in the index (no-op).
type IndexFlagger interface {
	SetSkipWorktree(ctx context.Context, dir string, paths []string, on bool) error
}

// File is one file to inject. Rel is relative to the workdir.
type File struct {
	Rel  string
	Data []byte
	Mode fs.FileMode // used for new files; existing files keep their mode. 0 = 0644
}

const (
	subdir       = "inject"
	manifestName = "manifest.json"
)

type manifest struct {
	Workdir string   `json:"workdir"`
	Entries []entry  `json:"entries"`
	Dirs    []string `json:"dirs,omitempty"` // created by us, in creation order
}

type entry struct {
	Rel          string `json:"rel"`
	Existed      bool   `json:"existed"`
	Mode         uint32 `json:"mode,omitempty"`   // original permission bits
	Backup       string `json:"backup,omitempty"` // file name under backup/
	WrittenSHA   string `json:"written_sha256"`
	SkipWorktree bool   `json:"skip_worktree,omitempty"`
}

// Injector manages the injected files of one workdir.
type Injector struct {
	mu      sync.Mutex
	workdir string
	dir     string // <stateDir>/inject
	flagger IndexFlagger
	m       manifest
}

// Open prepares an injector for workdir, keeping its manifest and backups in
// stateDir (outside the workdir, e.g. layout.RunDir.StateDir()). A leftover
// manifest from a crashed run is recovered first. flagger may be nil when the
// workdir is not a linked worktree (no skip-worktree).
func Open(ctx context.Context, workdir, stateDir string, flagger IndexFlagger) (*Injector, error) {
	if err := Recover(ctx, stateDir, flagger); err != nil {
		return nil, err
	}
	dir := filepath.Join(stateDir, subdir)
	if err := os.MkdirAll(filepath.Join(dir, "backup"), 0o700); err != nil {
		return nil, fmt.Errorf("inject: %w", err)
	}
	return &Injector{workdir: workdir, dir: dir, flagger: flagger, m: manifest{Workdir: workdir}}, nil
}

// Recover restores everything listed in a leftover manifest under stateDir.
// It is idempotent and a no-op without a manifest.
func Recover(ctx context.Context, stateDir string, flagger IndexFlagger) error {
	dir := filepath.Join(stateDir, subdir)
	data, err := os.ReadFile(filepath.Join(dir, manifestName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inject: %w", err)
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("inject: corrupt manifest %s: %w", dir, err)
	}
	in := &Injector{workdir: m.Workdir, dir: dir, flagger: flagger, m: m}
	return in.Withdraw(ctx)
}

// VerifyBrief checks the brief's digest.
func VerifyBrief(b arp.Brief) error {
	sum := sha256.Sum256([]byte(b.Content))
	if !strings.EqualFold(hex.EncodeToString(sum[:]), b.SHA256) {
		return errors.New("inject: brief sha256 does not match its content")
	}
	return nil
}

// InjectBrief puts the brief into the provider's brief file (Caps.BriefFile,
// relative to the workdir): it creates the file, appends the block, or
// replaces an existing block. An empty brief injects nothing.
func (in *Injector) InjectBrief(ctx context.Context, briefFile string, b arp.Brief) error {
	if err := VerifyBrief(b); err != nil {
		return err
	}
	if b.Content == "" {
		return nil
	}
	in.mu.Lock()
	orig, err := in.originalLocked(briefFile)
	in.mu.Unlock()
	if err != nil {
		return err
	}
	return in.WriteFiles(ctx, []File{{Rel: briefFile, Data: RenderBrief(orig, b.Content)}})
}

// originalLocked returns the user's bytes of rel: the backup if we already
// touched it, else the current content (nil if absent).
func (in *Injector) originalLocked(rel string) ([]byte, error) {
	for _, e := range in.m.Entries {
		if e.Rel == rel {
			if !e.Existed {
				return nil, nil
			}
			return os.ReadFile(filepath.Join(in.dir, "backup", e.Backup))
		}
	}
	p, err := in.path(rel)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// RenderBrief returns orig with the brief block appended, or with an existing
// block replaced. Line endings follow the file (CRLF if it uses CRLF).
func RenderBrief(orig []byte, content string) []byte {
	eol := "\n"
	if bytes.Contains(orig, []byte("\r\n")) {
		eol = "\r\n"
	}
	body := strings.ReplaceAll(content, "\r\n", "\n")
	body = strings.TrimRight(body, "\n")
	if eol != "\n" {
		body = strings.ReplaceAll(body, "\n", eol)
	}
	block := BeginMarker + eol + body + eol + EndMarker + eol

	if b := bytes.Index(orig, []byte(BeginMarker)); b >= 0 {
		if rest := bytes.Index(orig[b:], []byte(EndMarker)); rest >= 0 {
			end := b + rest + len(EndMarker)
			switch {
			case bytes.HasPrefix(orig[end:], []byte("\r\n")):
				end += 2
			case bytes.HasPrefix(orig[end:], []byte("\n")):
				end++
			}
			out := append([]byte{}, orig[:b]...)
			out = append(out, block...)
			return append(out, orig[end:]...)
		}
	}
	if len(orig) == 0 {
		return []byte(block)
	}
	out := append([]byte{}, orig...)
	if !bytes.HasSuffix(out, []byte("\n")) {
		out = append(out, eol...)
	}
	out = append(out, eol...) // one blank line before the block
	return append(out, block...)
}

// WriteFiles writes files into the workdir, recording each in the manifest
// before touching it.
func (in *Injector) WriteFiles(ctx context.Context, files []File) error {
	in.mu.Lock()
	defer in.mu.Unlock()

	type planned struct {
		path string
		mode fs.FileMode
		data []byte
	}
	var plan []planned
	var newSkip []string
	seen := map[string]bool{}
	for _, f := range files {
		p, err := in.path(f.Rel)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(filepath.Clean(f.Rel))
		if seen[rel] {
			return fmt.Errorf("inject: %s listed twice", rel)
		}
		seen[rel] = true
		if err := in.planDirs(filepath.Dir(rel)); err != nil {
			return err
		}
		sum := sha256.Sum256(f.Data)
		i := in.find(rel)
		if i < 0 {
			e := entry{Rel: rel}
			fi, err := os.Lstat(p)
			switch {
			case errors.Is(err, fs.ErrNotExist):
			case err != nil:
				return fmt.Errorf("inject: %w", err)
			case !fi.Mode().IsRegular():
				// A symlinked CLAUDE.md would be replaced by a regular file
				// (or written through to its target): refuse.
				return fmt.Errorf("inject: %s is not a regular file", rel)
			default:
				orig, err := os.ReadFile(p)
				if err != nil {
					return fmt.Errorf("inject: %w", err)
				}
				e.Existed, e.Mode = true, uint32(fi.Mode().Perm())
				e.Backup = strconv.Itoa(len(in.m.Entries)) + "-" + layout.Sanitize(filepath.Base(rel))
				if err := layout.WriteFileAtomic(filepath.Join(in.dir, "backup", e.Backup), orig, 0o600); err != nil {
					return fmt.Errorf("inject: backup %s: %w", rel, err)
				}
				if in.flagger != nil {
					e.SkipWorktree = true
					newSkip = append(newSkip, rel)
				}
			}
			in.m.Entries = append(in.m.Entries, e)
			i = len(in.m.Entries) - 1
		}
		in.m.Entries[i].WrittenSHA = hex.EncodeToString(sum[:])
		mode := f.Mode.Perm()
		if in.m.Entries[i].Existed {
			mode = fs.FileMode(in.m.Entries[i].Mode)
		} else if mode == 0 {
			mode = 0o644
		}
		plan = append(plan, planned{path: p, mode: mode, data: f.Data})
	}
	// Durable intent first: from here on a crash is undone by Recover.
	if err := in.saveLocked(); err != nil {
		return err
	}
	if len(newSkip) > 0 {
		if err := in.flagger.SetSkipWorktree(ctx, in.workdir, newSkip, true); err != nil {
			return fmt.Errorf("inject: skip-worktree: %w", err)
		}
	}
	for _, d := range in.m.Dirs {
		if err := os.MkdirAll(filepath.Join(in.workdir, filepath.FromSlash(d)), 0o755); err != nil {
			return fmt.Errorf("inject: %w", err)
		}
	}
	for _, p := range plan {
		if err := layout.WriteFileAtomic(p.path, p.data, p.mode); err != nil {
			return fmt.Errorf("inject: write %s: %w", p.path, err)
		}
	}
	return nil
}

// planDirs records the missing parent directories of a file (relative,
// slash-separated) so Withdraw can remove them, and refuses symlinked parents
// that would lead the write outside the workdir.
func (in *Injector) planDirs(relDir string) error {
	if relDir == "." || relDir == "" {
		return nil
	}
	parts := strings.Split(relDir, "/")
	for i := range parts {
		d := strings.Join(parts[:i+1], "/")
		fi, err := os.Lstat(filepath.Join(in.workdir, filepath.FromSlash(d)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if !slices.Contains(in.m.Dirs, d) {
				in.m.Dirs = append(in.m.Dirs, d)
			}
		case err != nil:
			return fmt.Errorf("inject: %w", err)
		case !fi.IsDir():
			return fmt.Errorf("inject: %s is not a directory", d)
		}
	}
	return nil
}

// Paths lists every path (relative, slash-separated) the injector wrote or
// created, directories included.
func (in *Injector) Paths() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	var out []string
	for _, e := range in.m.Entries {
		out = append(out, e.Rel)
	}
	return append(out, in.m.Dirs...)
}

// Withdraw takes everything back out of the workdir: existing files get the
// user's original bytes and mode, created files and directories are removed,
// skip-worktree is cleared. Call it before the finalize auto-commit.
//
// The original always wins: if the agent edited an injected file, its version
// is kept under <stateDir>/inject/conflicts for inspection, never committed.
// Withdraw is idempotent; on error the manifest stays for a later Recover.
func (in *Injector) Withdraw(ctx context.Context) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	var errs []error
	var unskip []string
	for i := len(in.m.Entries) - 1; i >= 0; i-- {
		e := in.m.Entries[i]
		if err := in.restoreLocked(e); err != nil {
			errs = append(errs, err)
		}
		if e.SkipWorktree {
			unskip = append(unskip, e.Rel)
		}
	}
	if len(unskip) > 0 && in.flagger != nil {
		slices.Sort(unskip)
		if err := in.flagger.SetSkipWorktree(ctx, in.workdir, unskip, false); err != nil {
			errs = append(errs, fmt.Errorf("inject: clear skip-worktree: %w", err))
		}
	}
	for i := len(in.m.Dirs) - 1; i >= 0; i-- {
		// Only if empty: the agent may have put its own files there.
		_ = os.Remove(filepath.Join(in.workdir, filepath.FromSlash(in.m.Dirs[i])))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	in.m = manifest{Workdir: in.workdir}
	if err := os.Remove(filepath.Join(in.dir, manifestName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inject: %w", err)
	}
	_ = os.RemoveAll(filepath.Join(in.dir, "backup"))
	return os.MkdirAll(filepath.Join(in.dir, "backup"), 0o700)
}

func (in *Injector) restoreLocked(e entry) error {
	p, err := in.path(e.Rel)
	if err != nil {
		return err
	}
	cur, err := os.ReadFile(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		cur = nil
	case err != nil:
		return fmt.Errorf("inject: %w", err)
	}
	if cur != nil {
		sum := sha256.Sum256(cur)
		if hex.EncodeToString(sum[:]) != e.WrittenSHA && !in.isOriginal(e, cur) {
			in.keepConflict(e, cur)
		}
	}
	if !e.Existed {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("inject: %w", err)
		}
		return nil
	}
	orig, err := os.ReadFile(filepath.Join(in.dir, "backup", e.Backup))
	if err != nil {
		return fmt.Errorf("inject: backup of %s: %w", e.Rel, err)
	}
	if cur != nil && bytes.Equal(cur, orig) {
		return os.Chmod(p, fs.FileMode(e.Mode))
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("inject: %w", err)
	}
	if err := layout.WriteFileAtomic(p, orig, fs.FileMode(e.Mode)); err != nil {
		return fmt.Errorf("inject: restore %s: %w", e.Rel, err)
	}
	return nil
}

func (in *Injector) isOriginal(e entry, cur []byte) bool {
	if !e.Existed {
		return false
	}
	orig, err := os.ReadFile(filepath.Join(in.dir, "backup", e.Backup))
	return err == nil && bytes.Equal(orig, cur)
}

func (in *Injector) keepConflict(e entry, cur []byte) {
	dir := filepath.Join(in.dir, "conflicts")
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	name := strings.ReplaceAll(e.Rel, "/", "__")
	_ = os.WriteFile(filepath.Join(dir, layout.Sanitize(name)), cur, 0o600)
}

func (in *Injector) find(rel string) int {
	for i, e := range in.m.Entries {
		if e.Rel == rel {
			return i
		}
	}
	return -1
}

func (in *Injector) path(rel string) (string, error) {
	r := filepath.FromSlash(rel)
	if !filepath.IsLocal(r) {
		return "", fmt.Errorf("inject: %q is not a local path", rel)
	}
	return filepath.Join(in.workdir, r), nil
}

func (in *Injector) saveLocked() error {
	data, err := json.MarshalIndent(in.m, "", "  ")
	if err != nil {
		return err
	}
	if err := layout.WriteFileAtomic(filepath.Join(in.dir, manifestName), data, 0o600); err != nil {
		return fmt.Errorf("inject: save manifest: %w", err)
	}
	return nil
}
