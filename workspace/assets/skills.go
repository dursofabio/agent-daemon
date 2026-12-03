// Package assets prepares what a run hands to the agent besides the brief:
// skills (downloaded by digest, cached, verified and unpacked into the
// provider's native skills directory) and the provider's MCP config file.
package assets

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/workspace/inject"
)

// ClaudeSkillsDir is where Claude Code looks for project skills, relative to
// the workdir.
const ClaudeSkillsDir = ".claude/skills"

// Fetcher downloads a skill archive (tar.gz) by its SHA-256. The ARP client
// implements it with GET arp.PathSkill(sha256) and the device token.
//
// Errors worth retrying (HTTP 408, 429 and 5xx, a dropped connection) should
// wrap ErrTransient; network errors (*net.OpError, *net.DNSError, timeouts)
// and a truncated body are recognized without it (see IsTransient). Anything
// else (404, 403...) is permanent.
type Fetcher interface {
	Fetch(ctx context.Context, sha256 string) (io.ReadCloser, error)
}

// Writer puts files into the workdir; *inject.Injector implements it, so the
// installed skills are in its manifest and come out with Withdraw.
type Writer interface {
	WriteFiles(ctx context.Context, files []inject.File) error
}

// Limits bound what a skill archive may contain.
type Limits struct {
	MaxArchiveBytes int64 // compressed download
	MaxTotalBytes   int64 // sum of the unpacked files
	MaxFileBytes    int64
	MaxEntries      int
}

// DefaultLimits are generous for skills (markdown and small scripts).
var DefaultLimits = Limits{
	MaxArchiveBytes: 16 << 20,
	MaxTotalBytes:   32 << 20,
	MaxFileBytes:    8 << 20,
	MaxEntries:      1000,
}

var (
	digestRe    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	skillNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// ErrDigestMismatch means the downloaded bytes do not hash to the requested
// digest.
var ErrDigestMismatch = errors.New("assets: skill archive digest mismatch")

// ErrTransient marks a Fetcher error worth retrying.
var ErrTransient = errors.New("assets: transient error")

// ErrUnavailable is matched by the error of a skill download whose transient
// failures lasted through every attempt (failure_reason asset_unavailable).
// The concrete error is an *UnavailableError.
var ErrUnavailable = errors.New("assets: skill temporarily unavailable")

// UnavailableError reports a skill that could not be downloaded because of
// transient failures. Its Unwrap exposes only ErrUnavailable: the last error
// is kept as text, so a timeout inside it is never mistaken for the caller's
// own cancellation.
type UnavailableError struct {
	Digest   string
	Attempts int
	Last     string // message of the last failure
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("assets: skill %s unavailable after %d attempts: %s", e.Digest, e.Attempts, e.Last)
}

func (e *UnavailableError) Unwrap() error { return ErrUnavailable }

// IsTransient reports whether a download error is worth retrying: it wraps
// ErrTransient, is a network error or a timeout, or the body ended early.
// Digest mismatches, oversized or unsafe archives and plain errors are not.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrTransient) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	// Errors that classify themselves (e.g. the ARP client's *Error) without
	// this package importing their source.
	var t interface{ Transient() bool }
	if errors.As(err, &t) && t.Transient() {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	var op *net.OpError
	var dns *net.DNSError
	return errors.As(err, &op) || errors.As(err, &dns)
}

// Retry is how a Cache retries transient download failures.
type Retry struct {
	// Attempts is the total number of tries; default DefaultRetryAttempts.
	Attempts int
	// Backoff returns the wait before try n+1 (n starts at 1); default
	// DefaultBackoff. Tests use a function returning 0.
	Backoff func(n int) time.Duration
}

// DefaultRetryAttempts is the default number of download tries.
const DefaultRetryAttempts = 3

// DefaultBackoff waits about 300 ms, then 600 ms..., each with ±50% jitter.
func DefaultBackoff(n int) time.Duration {
	d := 300 * time.Millisecond << min(max(n-1, 0), 4)
	return d/2 + rand.N(d)
}

// Cache keeps verified skill archives by digest: <dir>/<sha256>.tar.gz.
type Cache struct {
	dir     string
	fetcher Fetcher
	limits  Limits
	retry   Retry

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// NewCache opens (creating it) a digest-addressed cache in dir.
func NewCache(dir string, f Fetcher, lim Limits) (*Cache, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("assets: %w", err)
	}
	c := &Cache{dir: dir, fetcher: f, limits: lim, locks: map[string]*sync.Mutex{}}
	c.SetRetry(Retry{})
	return c, nil
}

// SetRetry replaces the retry policy (zero fields take the defaults). Call it
// before use.
func (c *Cache) SetRetry(r Retry) {
	if r.Attempts <= 0 {
		r.Attempts = DefaultRetryAttempts
	}
	if r.Backoff == nil {
		r.Backoff = DefaultBackoff
	}
	c.retry = r
}

// Archive returns the path of the verified archive for digest, downloading
// it on a miss. A cached file is re-hashed on every use: a corrupted or
// tampered cache entry is dropped and fetched again.
//
// Transient download failures (IsTransient) are retried with backoff; when
// every attempt fails that way the error is an *UnavailableError. The
// caller's cancellation stops the retries and is returned as is.
func (c *Cache) Archive(ctx context.Context, digest string) (string, error) {
	if !digestRe.MatchString(digest) {
		return "", fmt.Errorf("assets: invalid skill digest %q", digest)
	}
	c.mu.Lock()
	lk := c.locks[digest]
	if lk == nil {
		lk = &sync.Mutex{}
		c.locks[digest] = lk
	}
	c.mu.Unlock()
	lk.Lock()
	defer lk.Unlock()

	p := filepath.Join(c.dir, digest+".tar.gz")
	if f, err := os.Open(p); err == nil {
		sum, err := hashReader(f, c.limits.MaxArchiveBytes)
		f.Close()
		if err == nil && sum == digest {
			return p, nil
		}
		_ = os.Remove(p)
	}

	for n := 1; ; n++ {
		err := c.download(ctx, digest, p)
		if err == nil {
			return p, nil
		}
		if cerr := ctx.Err(); cerr != nil {
			return "", fmt.Errorf("assets: fetch skill %s: %w", digest, cerr)
		}
		if !IsTransient(err) {
			return "", err
		}
		if n >= c.retry.Attempts {
			return "", &UnavailableError{Digest: digest, Attempts: n, Last: err.Error()}
		}
		t := time.NewTimer(c.retry.Backoff(n))
		select {
		case <-ctx.Done():
			t.Stop()
			return "", fmt.Errorf("assets: fetch skill %s: %w", digest, ctx.Err())
		case <-t.C:
		}
	}
}

// download fetches digest once and moves the verified archive to p.
func (c *Cache) download(ctx context.Context, digest, p string) error {
	rc, err := c.fetcher.Fetch(ctx, digest)
	if err != nil {
		return fmt.Errorf("assets: fetch skill %s: %w", digest, err)
	}
	defer rc.Close()
	tmp, err := os.CreateTemp(c.dir, ".dl-*")
	if err != nil {
		return fmt.Errorf("assets: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	sum, err := hashReader(io.TeeReader(rc, tmp), c.limits.MaxArchiveBytes)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("assets: download skill %s: %w", digest, err)
	}
	if sum != digest {
		return fmt.Errorf("%w: want %s, got %s", ErrDigestMismatch, digest, sum)
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return fmt.Errorf("assets: %w", err)
	}
	return nil
}

func hashReader(r io.Reader, limit int64) (string, error) {
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(r, limit+1))
	if err != nil {
		return "", err
	}
	if n > limit {
		return "", fmt.Errorf("archive larger than %d bytes", limit)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// InstallSkills downloads (or takes from the cache) every skill, unpacks it
// safely and writes it through w under <skillsDir>/<name>/ in the workdir.
// It returns the installed paths, relative to the workdir and slash-separated.
//
// A skill whose directory already exists in the workdir (e.g. a skill of the
// repository with the same name) is an error: the user's files are never
// overwritten.
func (c *Cache) InstallSkills(ctx context.Context, w Writer, workdir, skillsDir string, skills []arp.Skill) ([]string, error) {
	var files []inject.File
	names := map[string]bool{}
	for _, s := range skills {
		if !skillNameRe.MatchString(s.Name) {
			return nil, fmt.Errorf("assets: invalid skill name %q", s.Name)
		}
		if names[s.Name] {
			return nil, fmt.Errorf("assets: skill %q listed twice", s.Name)
		}
		names[s.Name] = true
		base := path.Join(filepath.ToSlash(skillsDir), s.Name)
		if !filepath.IsLocal(filepath.FromSlash(base)) {
			return nil, fmt.Errorf("assets: skills dir %q is not local", skillsDir)
		}
		if _, err := os.Lstat(filepath.Join(workdir, filepath.FromSlash(base))); err == nil {
			return nil, fmt.Errorf("assets: %s already exists in the workdir", base)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("assets: %w", err)
		}
		p, err := c.Archive(ctx, strings.ToLower(s.SHA256))
		if err != nil {
			return nil, err
		}
		f, err := os.Open(p)
		if err != nil {
			return nil, fmt.Errorf("assets: %w", err)
		}
		entries, err := Unpack(f, c.limits)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("assets: skill %q: %w", s.Name, err)
		}
		for _, e := range entries {
			e.Rel = path.Join(base, e.Rel)
			files = append(files, e)
		}
	}
	if len(files) == 0 {
		return nil, nil
	}
	if err := w.WriteFiles(ctx, files); err != nil {
		return nil, err
	}
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Rel
	}
	return out, nil
}

// Unpack reads a skill tar.gz and returns its regular files, with paths
// relative to the skill root. It accepts only regular files and directories:
// symlinks, hardlinks and devices are rejected outright, as are absolute
// paths, ".." components and anything over the limits (counted on the
// decompressed bytes, so a gzip bomb stops early).
//
// Layout: if the archive has SKILL.md at its root, the root is the skill;
// otherwise a single top-level directory wrapping everything is stripped.
func Unpack(r io.Reader, lim Limits) ([]inject.File, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer func() { _ = gz.Close() }()
	// Bound the decompressed stream: content plus generous header overhead.
	budget := lim.MaxTotalBytes + int64(lim.MaxEntries+2)*4096
	tr := tar.NewReader(io.LimitReader(gz, budget))

	var files []inject.File
	dirs := map[string]bool{}
	var total int64
	count := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read archive: %w", err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		count++
		if count > lim.MaxEntries {
			return nil, fmt.Errorf("more than %d entries", lim.MaxEntries)
		}
		name, err := cleanName(hdr.Name)
		if err != nil {
			return nil, err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if name != "." {
				dirs[name] = true
			}
		case tar.TypeReg:
			if name == "." {
				return nil, fmt.Errorf("file entry with empty name")
			}
			if hdr.Size < 0 || hdr.Size > lim.MaxFileBytes {
				return nil, fmt.Errorf("%s: %d bytes exceeds the per-file limit", name, hdr.Size)
			}
			total += hdr.Size
			if total > lim.MaxTotalBytes {
				return nil, fmt.Errorf("archive unpacks to more than %d bytes", lim.MaxTotalBytes)
			}
			data, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			if int64(len(data)) != hdr.Size {
				return nil, fmt.Errorf("%s: size mismatch", name)
			}
			mode := fs.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				mode = 0o755
			}
			files = append(files, inject.File{Rel: name, Data: data, Mode: mode})
		default:
			return nil, fmt.Errorf("%s: entry type %q not allowed (only files and directories)", name, hdr.Typeflag)
		}
	}
	if len(files) == 0 {
		return nil, errors.New("archive has no files")
	}
	seen := map[string]bool{}
	for _, f := range files {
		if seen[f.Rel] || dirs[f.Rel] {
			return nil, fmt.Errorf("%s: duplicate entry", f.Rel)
		}
		seen[f.Rel] = true
	}
	for _, f := range files { // a file may not also be a parent directory
		for d := path.Dir(f.Rel); d != "."; d = path.Dir(d) {
			if seen[d] {
				return nil, fmt.Errorf("%s: path is both a file and a directory", d)
			}
		}
	}
	return stripTop(files), nil
}

func cleanName(name string) (string, error) {
	if name == "" || strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("unsafe path %q", name)
	}
	for _, part := range strings.Split(strings.TrimSuffix(name, "/"), "/") {
		if part == ".." {
			return "", fmt.Errorf("unsafe path %q", name)
		}
	}
	c := path.Clean(name)
	if c != "." && !filepath.IsLocal(filepath.FromSlash(c)) {
		return "", fmt.Errorf("unsafe path %q", name)
	}
	return c, nil
}

func stripTop(files []inject.File) []inject.File {
	var top string
	for _, f := range files {
		if f.Rel == "SKILL.md" {
			return files
		}
		first, _, nested := strings.Cut(f.Rel, "/")
		if !nested || (top != "" && first != top) {
			return files
		}
		top = first
	}
	out := slices.Clone(files)
	for i := range out {
		out[i].Rel = strings.TrimPrefix(out[i].Rel, top+"/")
	}
	return out
}
