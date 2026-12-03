// Package layout decides where the files of a subject (an issue, a story...)
// live on disk, and who owns them.
//
//	<root>/<workspace>-<tail>/<ISSUE-KEY>-<subject-tail>-<agent-tail>/
//	    workdir/        the agent's working directory (a linked worktree)
//	    logs/
//	    home/<provider> provider home (e.g. CODEX_HOME)
//	    .state/         daemon-private files (0700): inject manifest, MCP config, GC markers
//	    .task_owner     who owns the folder (JSON)
//	    .task_lock      flock held by the owning daemon process while it works
//
// The tail is the end of the UUID: a UUIDv7 starts with a timestamp shared by
// everything created in the same millisecond, the end is random.
//
// Every agent gets its own folder: two agents working on the same subject
// never share a worktree, a lease or the injected files. A run folder is
// keyed on (scope, subject, agent).
//
// The path chosen at the first run of an agent on a subject is frozen in an
// index under <root>/.index: renaming the issue never moves the folder.
//
// This package never deletes a run folder that still has content; deletion is
// a GC decision (package gc) taken while holding the folder's lock.
package layout

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Names inside a run folder.
const (
	WorkdirName = "workdir"
	LogsName    = "logs"
	HomeName    = "home"
	StateName   = ".state"
	OwnerName   = ".task_owner"
	LockName    = ".task_lock"

	indexName = ".index"
	trashName = ".trash"
)

// TailLen is the number of hex digits of an id kept in folder names.
const TailLen = 8

// maxNameLen caps a sanitized name segment (before "-<tail>").
const maxNameLen = 48

// Scope is the server-side container of subjects (the "<workspace>" segment).
// The RunAssignment does not carry it: the daemon supplies it (e.g. from the
// server profile it is registered with).
type Scope struct {
	Name string `json:"name"`
	ID   string `json:"id"`
}

// Subject identifies what the runs work on. Only Type and ID identify it;
// Key is the human key at first use and only influences the folder name.
type Subject struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Key  string `json:"key,omitempty"`
}

// Entry is one frozen mapping (subject, agent) → run folder.
type Entry struct {
	Scope   Scope   `json:"scope"`
	Subject Subject `json:"subject"`
	// AgentID is the agent the folder belongs to (agent.id of the assignment).
	AgentID   string    `json:"agent_id"`
	Rel       string    `json:"rel"` // relative to the root, slash-separated
	CreatedAt time.Time `json:"created_at"`

	Dir RunDir `json:"-"`
}

// RunDir is a run folder.
type RunDir struct{ Path string }

func (d RunDir) Workdir() string   { return filepath.Join(d.Path, WorkdirName) }
func (d RunDir) Logs() string      { return filepath.Join(d.Path, LogsName) }
func (d RunDir) StateDir() string  { return filepath.Join(d.Path, StateName) }
func (d RunDir) OwnerFile() string { return filepath.Join(d.Path, OwnerName) }
func (d RunDir) LockFile() string  { return filepath.Join(d.Path, LockName) }

// ProviderHome is the private home of a provider (e.g. CODEX_HOME). It is
// created on demand by the caller.
func (d RunDir) ProviderHome(provider string) string {
	return filepath.Join(d.Path, HomeName, Sanitize(provider))
}

// Layout is a root directory holding run folders.
type Layout struct {
	root string
	now  func() time.Time
}

// New opens (creating it if needed) a layout rooted at root. The root is
// canonicalized (lesson 19: /tmp is /private/tmp on macOS), so every path the
// layout hands out can be compared with others byte by byte.
func New(root string) (*Layout, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("layout: root %q is not absolute", root)
	}
	if err := os.MkdirAll(filepath.Join(root, indexName), 0o700); err != nil {
		return nil, fmt.Errorf("layout: %w", err)
	}
	canon, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("layout: %w", err)
	}
	return &Layout{root: canon, now: time.Now}, nil
}

// SetClock replaces the clock used for timestamps (tests). Call it before use.
func (l *Layout) SetClock(now func() time.Time) { l.now = now }

// Root returns the canonical root.
func (l *Layout) Root() string { return l.root }

// Resolve returns the run folder of an agent on a subject, creating it (and
// freezing its path) at the first call. Later calls return the same path even
// if the key or the scope name changed.
func (l *Layout) Resolve(scope Scope, sub Subject, agentID string) (Entry, error) {
	if scope.ID == "" || sub.ID == "" || sub.Type == "" || agentID == "" {
		return Entry{}, errors.New("layout: scope id, subject type, subject id and agent id are required")
	}
	unlock, err := l.lockIndex()
	if err != nil {
		return Entry{}, err
	}
	defer unlock()

	idx := l.indexFile(scope, sub, agentID)
	if e, err := l.readEntry(idx); err == nil {
		// The folder may have been removed by hand: recreate it in place.
		if err := makeRunDir(e.Dir.Path); err != nil {
			return Entry{}, err
		}
		return e, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Entry{}, err
	}

	wsDir := Sanitize(scope.Name) + "-" + Tail(scope.ID)
	keyName := sub.Key
	if keyName == "" {
		keyName = sub.Type
	}
	base := Sanitize(keyName) + "-" + Tail(sub.ID) + "-" + Tail(agentID)
	if err := os.MkdirAll(filepath.Join(l.root, wsDir), 0o755); err != nil {
		return Entry{}, fmt.Errorf("layout: %w", err)
	}
	var rel string
	for i := 1; ; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		err := os.Mkdir(filepath.Join(l.root, wsDir, name), 0o755)
		if err == nil {
			rel = wsDir + "/" + name
			break
		}
		if !errors.Is(err, fs.ErrExist) || i >= 100 {
			return Entry{}, fmt.Errorf("layout: %w", err)
		}
	}
	e := Entry{Scope: scope, Subject: sub, AgentID: agentID, Rel: rel, CreatedAt: l.now().UTC()}
	e.Dir = RunDir{Path: filepath.Join(l.root, filepath.FromSlash(rel))}
	if err := makeRunDir(e.Dir.Path); err != nil {
		return Entry{}, err
	}
	data, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return Entry{}, err
	}
	if err := WriteFileAtomic(idx, data, 0o600); err != nil {
		return Entry{}, fmt.Errorf("layout: freeze path: %w", err)
	}
	return e, nil
}

// Lookup returns the frozen entry of an agent on a subject without creating
// anything.
func (l *Layout) Lookup(scope Scope, sub Subject, agentID string) (Entry, bool, error) {
	e, err := l.readEntry(l.indexFile(scope, sub, agentID))
	if errors.Is(err, fs.ErrNotExist) {
		return Entry{}, false, nil
	}
	return e, err == nil, err
}

// Entries lists every frozen mapping. Folders on disk without an entry are
// not ours to manage and are never listed.
func (l *Layout) Entries() ([]Entry, error) {
	des, err := os.ReadDir(filepath.Join(l.root, indexName))
	if err != nil {
		return nil, fmt.Errorf("layout: %w", err)
	}
	var out []Entry
	for _, de := range des {
		if !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		e, err := l.readEntry(filepath.Join(l.root, indexName, de.Name()))
		if err != nil {
			continue // unreadable entry: unknown ownership, leave it alone
		}
		out = append(out, e)
	}
	return out, nil
}

// Discard deletes a run folder and forgets its mapping. The caller must hold
// the folder's lock (lk), which proves no run is using it. The folder is first
// renamed into <root>/.trash, so a new run of the same agent gets a fresh
// folder and never races with the deletion.
func (l *Layout) Discard(e Entry, lk *Lock) error {
	if lk == nil || lk.dir.Path != e.Dir.Path {
		return errors.New("layout: discard requires the folder's lock")
	}
	if err := l.CheckRunDir(e.Dir.Path); err != nil {
		return err
	}
	trash := filepath.Join(l.root, trashName)
	if err := os.MkdirAll(trash, 0o700); err != nil {
		return fmt.Errorf("layout: %w", err)
	}
	unlock, err := l.lockIndex()
	if err != nil {
		return err
	}
	dst := filepath.Join(trash, filepath.Base(e.Dir.Path)+"-"+randHex(4))
	if err := os.Rename(e.Dir.Path, dst); err != nil {
		unlock()
		return fmt.Errorf("layout: %w", err)
	}
	err = os.Remove(l.indexFile(e.Scope, e.Subject, e.AgentID))
	unlock()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("layout: %w", err)
	}
	// os.RemoveAll never follows symlinks: a link inside workdir pointing to
	// the user's checkout is removed, its target is not.
	return os.RemoveAll(dst)
}

// CheckRunDir verifies that path is exactly a run folder of this layout:
// canonical, not a symlink, two levels under the root. It is the guard every
// destructive operation goes through.
func (l *Layout) CheckRunDir(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("layout: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("layout: %s is not a directory", path)
	}
	canon, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("layout: %w", err)
	}
	rel, err := filepath.Rel(l.root, canon)
	if err != nil || canon != filepath.Clean(path) {
		return fmt.Errorf("layout: %s is not canonical", path)
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 2 || parts[0] == ".." || strings.HasPrefix(parts[0], ".") || strings.HasPrefix(parts[1], ".") {
		return fmt.Errorf("layout: %s is not a run folder under %s", path, l.root)
	}
	return nil
}

// HasContent reports whether a run folder holds anything besides the
// bookkeeping files and empty directories.
func HasContent(d RunDir) (bool, error) {
	found := errors.New("found")
	err := filepath.WalkDir(d.Path, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == d.Path {
			return nil
		}
		rel, _ := filepath.Rel(d.Path, p)
		switch rel {
		case OwnerName, LockName:
			return nil
		case StateName:
			return fs.SkipDir
		}
		if !de.IsDir() {
			return found
		}
		return nil
	})
	if errors.Is(err, found) {
		return true, nil
	}
	return false, err
}

func (l *Layout) indexFile(scope Scope, sub Subject, agentID string) string {
	h := sha256.Sum256([]byte(scope.ID + "\x00" + sub.Type + "\x00" + sub.ID + "\x00" + agentID))
	return filepath.Join(l.root, indexName, hex.EncodeToString(h[:16])+".json")
}

func (l *Layout) readEntry(path string) (Entry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Entry{}, err
	}
	var e Entry
	if err := json.Unmarshal(data, &e); err != nil {
		return Entry{}, fmt.Errorf("layout: %s: %w", path, err)
	}
	rel := filepath.FromSlash(e.Rel)
	if !filepath.IsLocal(rel) || strings.Count(e.Rel, "/") != 1 {
		return Entry{}, fmt.Errorf("layout: %s: invalid path %q", path, e.Rel)
	}
	e.Dir = RunDir{Path: filepath.Join(l.root, rel)}
	return e, nil
}

func makeRunDir(path string) error {
	for _, sub := range []string{"", WorkdirName, LogsName} {
		if err := os.MkdirAll(filepath.Join(path, sub), 0o755); err != nil {
			return fmt.Errorf("layout: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Join(path, StateName), 0o700); err != nil {
		return fmt.Errorf("layout: %w", err)
	}
	return nil
}

// Tail returns the last TailLen hex digits of a UUID (the random part of a
// UUIDv7). Ids that are not hex are hashed, so the tail is always safe.
func Tail(id string) string {
	h := strings.ToLower(strings.ReplaceAll(id, "-", ""))
	if len(h) >= TailLen && isHex(h) {
		return h[len(h)-TailLen:]
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:TailLen]
}

func isHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Sanitize turns an arbitrary name into a safe single path segment:
// [A-Za-z0-9._-] only, no leading dot, at most 48 bytes, never empty.
func Sanitize(s string) string {
	var b strings.Builder
	dash := false
	for _, c := range s {
		ok := c < 128 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-')
		if !ok {
			if !dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = true
			continue
		}
		b.WriteRune(c)
		dash = c == '-'
	}
	out := strings.Trim(b.String(), ".-")
	if len(out) > maxNameLen {
		out = strings.TrimRight(out[:maxNameLen], ".-")
	}
	if out == "" {
		return "x"
	}
	return out
}

// WriteFileAtomic writes data to path through a synced temp file and a rename.
func WriteFileAtomic(path string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after a successful rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	_ = f.Sync() // some filesystems refuse fsync on directories
	return nil
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
