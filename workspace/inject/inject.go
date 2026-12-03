// Package inject writes the daemon's files into a run's working directory
// (the brief block in CLAUDE.md / AGENTS.md, skills...) and takes them back
// out, restoring the user's bytes exactly.
//
// Every write is preceded by a durable manifest entry with a backup of the
// original bytes, so a crash at any point is undone by Recover at the next
// start. When the agent did not touch an injected file, restoring never
// reconstructs the original by stripping the block: it writes the backup
// back, so CRLF files and files without a final newline come back byte for
// byte.
//
// The agent's own edits to an injected brief file are its work and are kept:
// Withdraw removes only the daemon's block (and the separator added before
// it), provided the block is still there byte for byte. When it is not (the
// agent edited or removed it), the original is restored and the agent's
// version is saved as a conflict (Conflicts) for the caller to preserve.
//
// A brief file that is a symlink (CLAUDE.md -> AGENTS.md) is followed when it
// resolves to a regular file inside the root (the worktree): the target is
// written, backed up and restored, and the link is left alone. A symlink
// leading outside the root, into .git, to a directory or nowhere is refused.
//
// Keeping injected files out of commits:
//   - files that already existed (tracked in a linked worktree) get
//     skip-worktree while they are modified, so neither the agent's
//     "git add -A" nor the finalize auto-commit picks them up (lesson 17:
//     info/exclude belongs to the user, never touch it);
//   - files the injector created have no index entry, so skip-worktree cannot
//     hide them: the integration MUST call Withdraw before the finalize
//     auto-commit, which deletes them (and the directories it created), or
//     leaves only the agent's own content in a created brief file.
//     Paths lists them, so finalize can also check that the agent did not
//     commit one of them itself during the run (see Unrender).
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
	"path"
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

	block []byte // the brief block inside Data (InjectBrief only)
}

// Option configures Open.
type Option func(*Injector)

// WithRoot bounds the injector to root, a directory containing the workdir
// (the worktree root when the agent runs in a subpath). Paths in the
// manifest, in Paths and in the IndexFlagger calls are relative to it, and a
// symlinked brief file may resolve anywhere inside it. Default: the workdir.
func WithRoot(root string) Option {
	return func(in *Injector) {
		if root != "" {
			in.root = root
		}
	}
}

const (
	subdir        = "inject"
	manifestName  = "manifest.json"
	conflictsDir  = "conflicts"
	conflictIndex = "index.json"
)

type manifest struct {
	Workdir string `json:"workdir"`
	// Root is what entries and dirs are relative to; "" means Workdir
	// (manifests written before roots existed).
	Root    string   `json:"root,omitempty"`
	Entries []entry  `json:"entries"`
	Dirs    []string `json:"dirs,omitempty"` // created by us, in creation order
}

type entry struct {
	Rel string `json:"rel"` // the file written, root-relative
	// Link is the symlink the caller named (root-relative) when it resolved
	// to Rel; it is never written.
	Link         string `json:"link,omitempty"`
	Existed      bool   `json:"existed"`
	Mode         uint32 `json:"mode,omitempty"`   // original permission bits
	Backup       string `json:"backup,omitempty"` // file name under backup/
	WrittenSHA   string `json:"written_sha256"`
	SkipWorktree bool   `json:"skip_worktree,omitempty"`
	// Block is the exact brief block written (brief files only): Withdraw
	// removes it from the agent's version when it is still there intact.
	Block []byte `json:"block,omitempty"`
	// Withdrawn: the file was already taken back by a Withdraw that failed
	// later on. A retry must not run the strip again (it would see the
	// agent's version without our block and call it a conflict).
	Withdrawn bool `json:"withdrawn,omitempty"`
}

// Injector manages the injected files of one workdir.
type Injector struct {
	mu      sync.Mutex
	workdir string
	root    string
	prefix  string // workdir relative to root, slash-separated, "" if equal
	dir     string // <stateDir>/inject
	flagger IndexFlagger
	m       manifest
}

// Open prepares an injector for workdir, keeping its manifest and backups in
// stateDir (outside the workdir, e.g. layout.RunDir.StateDir()). A leftover
// manifest from a crashed run is recovered first. flagger may be nil when the
// workdir is not a linked worktree (no skip-worktree).
func Open(ctx context.Context, workdir, stateDir string, flagger IndexFlagger, opts ...Option) (*Injector, error) {
	if err := Recover(ctx, stateDir, flagger); err != nil {
		return nil, err
	}
	in := &Injector{workdir: workdir, root: workdir, dir: filepath.Join(stateDir, subdir), flagger: flagger}
	for _, o := range opts {
		o(in)
	}
	prefix, err := relWithin(in.root, workdir)
	if err != nil {
		return nil, err
	}
	in.prefix = prefix
	if err := os.MkdirAll(filepath.Join(in.dir, "backup"), 0o700); err != nil {
		return nil, fmt.Errorf("inject: %w", err)
	}
	in.m = manifest{Workdir: workdir, Root: in.root}
	return in, nil
}

// relWithin returns p relative to root (slash-separated, "" if equal),
// comparing canonical paths (lesson 19).
func relWithin(root, p string) (string, error) {
	cr, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("inject: %w", err)
	}
	cp, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("inject: %w", err)
	}
	r, err := filepath.Rel(cr, cp)
	if err != nil || (r != "." && !filepath.IsLocal(r)) {
		return "", fmt.Errorf("inject: workdir %s is not inside root %s", p, root)
	}
	if r == "." {
		return "", nil
	}
	return filepath.ToSlash(r), nil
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
	root := m.Root
	if root == "" {
		root = m.Workdir
	}
	in := &Injector{workdir: m.Workdir, root: root, dir: dir, flagger: flagger, m: m}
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
// replaces an existing block. A brief file that is a symlink to a regular
// file inside the root is followed (see the package doc). An empty brief
// injects nothing.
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
	out, block := render(orig, b.Content)
	return in.WriteFiles(ctx, []File{{Rel: briefFile, Data: out, block: block}})
}

// originalLocked returns the user's bytes of rel (workdir-relative): the
// backup if we already touched it, else the current content (nil if absent).
func (in *Injector) originalLocked(rel string) ([]byte, error) {
	target, _, err := in.resolve(rel)
	if err != nil {
		return nil, err
	}
	if i := in.find(target); i >= 0 {
		e := in.m.Entries[i]
		if !e.Existed {
			return nil, nil
		}
		return os.ReadFile(filepath.Join(in.dir, "backup", e.Backup))
	}
	data, err := os.ReadFile(in.abs(target))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// RenderBrief returns orig with the brief block appended, or with an existing
// block replaced. Line endings follow the file (CRLF if it uses CRLF).
func RenderBrief(orig []byte, content string) []byte {
	out, _ := render(orig, content)
	return out
}

func render(orig []byte, content string) (out, block []byte) {
	eol := eolOf(orig)
	body := strings.ReplaceAll(content, "\r\n", "\n")
	body = strings.TrimRight(body, "\n")
	if eol != "\n" {
		body = strings.ReplaceAll(body, "\n", eol)
	}
	block = []byte(BeginMarker + eol + body + eol + EndMarker + eol)

	if b, end, ok := findBlock(orig); ok {
		out = append([]byte{}, orig[:b]...)
		out = append(out, block...)
		return append(out, orig[end:]...), block
	}
	if len(orig) == 0 {
		return slices.Clone(block), block
	}
	out = append([]byte{}, orig...)
	out = append(out, separator(orig)...)
	return append(out, block...), block
}

func eolOf(data []byte) string {
	if bytes.Contains(data, []byte("\r\n")) {
		return "\r\n"
	}
	return "\n"
}

// separator is what render puts between a non-empty original without a
// block and the appended block: a line ending if the last line is not
// terminated, then one blank line.
func separator(orig []byte) []byte {
	eol := eolOf(orig)
	if !bytes.HasSuffix(orig, []byte("\n")) {
		return []byte(eol + eol)
	}
	return []byte(eol)
}

// findBlock locates the first block of data: from the begin marker to the
// end marker after it, plus the line ending that follows.
func findBlock(data []byte) (begin, end int, ok bool) {
	b := bytes.Index(data, []byte(BeginMarker))
	if b < 0 {
		return 0, 0, false
	}
	r := bytes.Index(data[b:], []byte(EndMarker))
	if r < 0 {
		return 0, 0, false
	}
	end = b + r + len(EndMarker)
	switch {
	case bytes.HasPrefix(data[end:], []byte("\r\n")):
		end += 2
	case bytes.HasPrefix(data[end:], []byte("\n")):
		end++
	}
	return b, end, true
}

// singleBlock is findBlock when data holds exactly one of each marker.
func singleBlock(data []byte) (begin, end int, ok bool) {
	if bytes.Count(data, []byte(BeginMarker)) != 1 || bytes.Count(data, []byte(EndMarker)) != 1 {
		return 0, 0, false
	}
	return findBlock(data)
}

// Unrender removes the brief block from cur, a version of a brief file that
// started as orig (nil if the daemon created the file), keeping everything
// else: the block and the separator render added before it go, an original
// block that render replaced comes back. The block is located by its
// markers, whatever its content; ok is false when cur does not hold exactly
// one well-formed block. Finalize uses it on the agent's commits.
func Unrender(cur, orig []byte) (out []byte, ok bool) {
	b, e, ok := singleBlock(cur)
	if !ok {
		return nil, false
	}
	return unrender(cur, b, e, orig), true
}

// unrender removes cur[b:e], the block render put into orig, and the
// separator in front of it.
func unrender(cur []byte, b, e int, orig []byte) []byte {
	before, after := cur[:b], cur[e:]
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	if ob, oe, ok := findBlock(orig); ok {
		return join(before, orig[ob:oe], after) // render replaced the user's block
	}
	if len(orig) == 0 {
		if len(before) == 0 {
			after = bytes.TrimLeft(after, "\r\n")
		}
		return join(before, after)
	}
	sep := separator(orig)
	if bytes.HasSuffix(before, sep) {
		if len(after) == 0 {
			before = before[:len(before)-len(sep)]
		} else {
			// Keep the user's last line terminated before the agent's text.
			before = before[:len(before)-len(eolOf(orig))]
		}
	}
	return join(before, after)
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
		target, link, err := in.resolve(f.Rel)
		if err != nil {
			return err
		}
		if seen[target] {
			return fmt.Errorf("inject: %s listed twice", target)
		}
		seen[target] = true
		if link == "" {
			if err := in.planDirs(filepath.ToSlash(filepath.Dir(filepath.Clean(filepath.FromSlash(f.Rel))))); err != nil {
				return err
			}
		}
		p := in.abs(target)
		sum := sha256.Sum256(f.Data)
		i := in.find(target)
		if i < 0 {
			e := entry{Rel: target, Link: link}
			fi, err := os.Lstat(p)
			switch {
			case errors.Is(err, fs.ErrNotExist):
			case err != nil:
				return fmt.Errorf("inject: %w", err)
			case !fi.Mode().IsRegular():
				return fmt.Errorf("inject: %s is not a regular file", f.Rel)
			default:
				orig, err := os.ReadFile(p)
				if err != nil {
					return fmt.Errorf("inject: %w", err)
				}
				e.Existed, e.Mode = true, uint32(fi.Mode().Perm())
				e.Backup = strconv.Itoa(len(in.m.Entries)) + "-" + layout.Sanitize(path.Base(target))
				if err := layout.WriteFileAtomic(filepath.Join(in.dir, "backup", e.Backup), orig, 0o600); err != nil {
					return fmt.Errorf("inject: backup %s: %w", target, err)
				}
				if in.flagger != nil {
					e.SkipWorktree = true
					newSkip = append(newSkip, target)
					if link != "" {
						newSkip = append(newSkip, link)
					}
				}
			}
			in.m.Entries = append(in.m.Entries, e)
			i = len(in.m.Entries) - 1
		}
		in.m.Entries[i].WrittenSHA = hex.EncodeToString(sum[:])
		in.m.Entries[i].Withdrawn = false
		in.m.Entries[i].Block = slices.Clone(f.block)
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
		if err := in.flagger.SetSkipWorktree(ctx, in.root, newSkip, true); err != nil {
			return fmt.Errorf("inject: skip-worktree: %w", err)
		}
	}
	for _, d := range in.m.Dirs {
		if err := os.MkdirAll(in.abs(d), 0o755); err != nil {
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

// resolve maps a workdir-relative name to the root-relative file to write.
// A symlink is followed only to a regular file inside the root, outside
// .git; link is then the root-relative symlink, else "".
func (in *Injector) resolve(rel string) (target, link string, err error) {
	r := filepath.FromSlash(rel)
	if !filepath.IsLocal(r) {
		return "", "", fmt.Errorf("inject: %q is not a local path", rel)
	}
	name := path.Join(in.prefix, filepath.ToSlash(filepath.Clean(r)))
	p := in.abs(name)
	if !isSymlink(p) {
		return name, "", nil // the caller checks what is there
	}
	real, err := filepath.EvalSymlinks(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", fmt.Errorf("inject: %s is a dangling symlink", rel)
	}
	if err != nil {
		return "", "", fmt.Errorf("inject: %s: %w", rel, err)
	}
	croot, err := filepath.EvalSymlinks(in.root)
	if err != nil {
		return "", "", fmt.Errorf("inject: %w", err)
	}
	rr, err := filepath.Rel(croot, real)
	if err != nil || !filepath.IsLocal(rr) {
		return "", "", fmt.Errorf("inject: %s is a symlink to %s, outside the worktree", rel, real)
	}
	target = filepath.ToSlash(rr)
	if slices.Contains(strings.Split(target, "/"), ".git") {
		return "", "", fmt.Errorf("inject: %s is a symlink into .git (%s)", rel, target)
	}
	st, err := os.Lstat(real)
	if err != nil {
		return "", "", fmt.Errorf("inject: %s: %w", rel, err)
	}
	if !st.Mode().IsRegular() {
		return "", "", fmt.Errorf("inject: %s is a symlink to %s, which is not a regular file", rel, target)
	}
	return target, name, nil
}

func isSymlink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&fs.ModeSymlink != 0
}

// planDirs records the missing parent directories of a file (workdir-relative
// directory, slash-separated) so Withdraw can remove them, and refuses
// symlinked parents that would lead the write outside the workdir.
func (in *Injector) planDirs(relDir string) error {
	if relDir == "." || relDir == "" {
		return nil
	}
	parts := strings.Split(relDir, "/")
	for i := range parts {
		d := path.Join(in.prefix, strings.Join(parts[:i+1], "/"))
		fi, err := os.Lstat(in.abs(d))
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

// Paths lists every path the injector wrote or created, directories
// included, relative to the root (WithRoot; default the workdir) and
// slash-separated. A symlinked brief file is listed as its target.
func (in *Injector) Paths() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	var out []string
	for _, e := range in.m.Entries {
		out = append(out, e.Rel)
	}
	return append(out, in.m.Dirs...)
}

// Briefs lists the brief files written (root-relative, targets of symlinks).
func (in *Injector) Briefs() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	var out []string
	for _, e := range in.m.Entries {
		if e.Block != nil {
			out = append(out, e.Rel)
		}
	}
	return out
}

// Withdraw takes everything back out of the workdir: untouched files get the
// user's original bytes and mode, created files and directories are removed,
// skip-worktree is cleared. Call it before the finalize auto-commit.
//
// When the agent changed a brief file and the daemon's block is still in it
// byte for byte (exactly once), only the block and its separator are
// removed: the agent's edits stay, and a brief file the daemon created stays
// if anything but whitespace is left. Otherwise (block edited or removed, or
// any other injected file changed) the original wins and the agent's version
// is saved as a conflict (see Conflicts) before it is overwritten.
// Withdraw is idempotent; on error the manifest stays for a later Recover.
func (in *Injector) Withdraw(ctx context.Context) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	var errs []error
	var unskip []string
	for i := len(in.m.Entries) - 1; i >= 0; i-- {
		e := in.m.Entries[i]
		if !e.Withdrawn {
			if err := in.restoreLocked(e); err != nil {
				errs = append(errs, err)
			} else {
				in.m.Entries[i].Withdrawn = true
				if err := in.saveLocked(); err != nil {
					errs = append(errs, err)
				}
			}
		}
		if e.SkipWorktree {
			unskip = append(unskip, e.Rel)
			if e.Link != "" {
				unskip = append(unskip, e.Link)
			}
		}
	}
	if len(unskip) > 0 && in.flagger != nil {
		slices.Sort(unskip)
		if err := in.flagger.SetSkipWorktree(ctx, in.root, slices.Compact(unskip), false); err != nil {
			errs = append(errs, fmt.Errorf("inject: clear skip-worktree: %w", err))
		}
	}
	for i := len(in.m.Dirs) - 1; i >= 0; i-- {
		// Only if empty: the agent may have put its own files there.
		_ = os.Remove(in.abs(in.m.Dirs[i]))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	in.m = manifest{Workdir: in.workdir, Root: in.root}
	if err := os.Remove(filepath.Join(in.dir, manifestName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inject: %w", err)
	}
	_ = os.RemoveAll(filepath.Join(in.dir, "backup"))
	return os.MkdirAll(filepath.Join(in.dir, "backup"), 0o700)
}

func (in *Injector) restoreLocked(e entry) error {
	if !filepath.IsLocal(filepath.FromSlash(e.Rel)) {
		return fmt.Errorf("inject: manifest path %q is not local", e.Rel)
	}
	p := in.abs(e.Rel)
	// Never follow what is there now: a symlink the agent put in place of
	// the file is replaced (rename), not written through or read.
	var cur []byte
	var curMode fs.FileMode
	present := false
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("inject: %w", err)
	case fi.Mode().IsRegular():
		if cur, err = os.ReadFile(p); err != nil {
			return fmt.Errorf("inject: %w", err)
		}
		present, curMode = true, fi.Mode().Perm()
	}
	var orig []byte
	if e.Existed {
		if orig, err = os.ReadFile(filepath.Join(in.dir, "backup", e.Backup)); err != nil {
			return fmt.Errorf("inject: backup of %s: %w", e.Rel, err)
		}
	}
	sum := sha256.Sum256(cur)
	untouched := hex.EncodeToString(sum[:]) == e.WrittenSHA || (e.Existed && bytes.Equal(cur, orig))
	changed := present && !untouched
	if changed && e.Block != nil {
		if out, ok := stripExact(cur, orig, e.Block); ok {
			switch {
			case e.Existed:
				return writeBack(p, cur, out, fs.FileMode(e.Mode))
			case len(bytes.TrimSpace(out)) > 0:
				return writeBack(p, cur, out, curMode) // now the agent's file
			}
			changed = false // only our block was there: remove the file
		}
	}
	if changed {
		if err := in.keepConflict(p, cur); err != nil {
			return err
		}
	}
	if !e.Existed {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("inject: %w", err)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("inject: %w", err)
	}
	return writeBack(p, cur, orig, fs.FileMode(e.Mode))
}

// writeBack puts data at p with mode, skipping the write when p already
// holds it.
func writeBack(p string, cur, data []byte, mode fs.FileMode) error {
	if cur != nil && bytes.Equal(cur, data) {
		return os.Chmod(p, mode)
	}
	if err := layout.WriteFileAtomic(p, data, mode); err != nil {
		return fmt.Errorf("inject: restore %s: %w", p, err)
	}
	return nil
}

// stripExact removes block, which must appear in cur exactly once and be its
// only brief block, together with the separator render put before it.
func stripExact(cur, orig, block []byte) ([]byte, bool) {
	if bytes.Count(cur, block) != 1 {
		return nil, false
	}
	b, e, ok := singleBlock(cur)
	if !ok || !bytes.Equal(cur[b:e], block) {
		return nil, false
	}
	return unrender(cur, b, e, orig), true
}

// Conflict is the agent's version of an injected file that Withdraw replaced
// with the original (the daemon's block was edited or removed). The caller
// should preserve it (e.g. in a git ref) and then call ClearConflicts.
type Conflict struct {
	Path string // absolute path of the file in the workdir's tree
	Data []byte
}

type conflictRecord struct {
	Path   string `json:"path"`
	File   string `json:"file"` // name under conflicts/
	SHA256 string `json:"sha256"`
}

// keepConflict saves the agent's version of p durably, before it is
// overwritten. The same content for the same path is saved once.
func (in *Injector) keepConflict(p string, cur []byte) error {
	dir := filepath.Join(in.dir, conflictsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("inject: %w", err)
	}
	idx, err := readConflictIndex(dir)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(cur)
	rec := conflictRecord{Path: p, SHA256: hex.EncodeToString(sum[:])}
	for _, c := range idx {
		if c.Path == rec.Path && c.SHA256 == rec.SHA256 {
			return nil
		}
	}
	rec.File = strconv.Itoa(len(idx)) + "-" + layout.Sanitize(filepath.Base(p))
	if err := layout.WriteFileAtomic(filepath.Join(dir, rec.File), cur, 0o600); err != nil {
		return fmt.Errorf("inject: save the agent's version of %s: %w", p, err)
	}
	data, err := json.MarshalIndent(append(idx, rec), "", "  ")
	if err != nil {
		return err
	}
	if err := layout.WriteFileAtomic(filepath.Join(dir, conflictIndex), data, 0o600); err != nil {
		return fmt.Errorf("inject: save the agent's version of %s: %w", p, err)
	}
	return nil
}

func readConflictIndex(dir string) ([]conflictRecord, error) {
	data, err := os.ReadFile(filepath.Join(dir, conflictIndex))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inject: %w", err)
	}
	var idx []conflictRecord
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("inject: corrupt conflict index in %s: %w", dir, err)
	}
	return idx, nil
}

// Conflicts returns the agent's versions saved by Withdraw or Recover under
// stateDir, oldest first. They stay until ClearConflicts.
func Conflicts(stateDir string) ([]Conflict, error) {
	dir := filepath.Join(stateDir, subdir, conflictsDir)
	idx, err := readConflictIndex(dir)
	if err != nil {
		return nil, err
	}
	out := make([]Conflict, 0, len(idx))
	for _, c := range idx {
		data, err := os.ReadFile(filepath.Join(dir, filepath.Base(c.File)))
		if err != nil {
			return nil, fmt.Errorf("inject: %w", err)
		}
		out = append(out, Conflict{Path: c.Path, Data: data})
	}
	return out, nil
}

// ClearConflicts deletes the saved conflicts under stateDir.
func ClearConflicts(stateDir string) error {
	if err := os.RemoveAll(filepath.Join(stateDir, subdir, conflictsDir)); err != nil {
		return fmt.Errorf("inject: %w", err)
	}
	return nil
}

func (in *Injector) find(rel string) int {
	for i, e := range in.m.Entries {
		if e.Rel == rel {
			return i
		}
	}
	return -1
}

// abs joins a root-relative path to the root.
func (in *Injector) abs(rel string) string {
	return filepath.Join(in.root, filepath.FromSlash(rel))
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
