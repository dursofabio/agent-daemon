package assets

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/workspace/inject"
)

type entry struct {
	name     string
	typ      byte
	body     string
	linkname string
	mode     int64
}

func tgz(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Linkname: e.linkname, Mode: e.mode, Size: int64(len(e.body))}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type fakeFetcher struct {
	blobs map[string][]byte // digest → bytes served (may not match)
	calls atomic.Int32
}

func (f *fakeFetcher) Fetch(_ context.Context, d string) (io.ReadCloser, error) {
	f.calls.Add(1)
	b, ok := f.blobs[d]
	if !ok {
		return nil, errors.New("404")
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

type recWriter struct{ files []inject.File }

func (w *recWriter) WriteFiles(_ context.Context, fs []inject.File) error {
	w.files = append(w.files, fs...)
	return nil
}

func TestInstallSkillsCachesAndStripsTopDir(t *testing.T) {
	arch := tgz(t,
		entry{name: "review/", typ: tar.TypeDir},
		entry{name: "review/SKILL.md", body: "# review"},
		entry{name: "review/scripts/run.sh", body: "#!/bin/sh", mode: 0o4755},
	)
	d := digest(arch)
	f := &fakeFetcher{blobs: map[string][]byte{d: arch}}
	c, err := NewCache(t.TempDir(), f, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	wd := t.TempDir()
	for range 2 {
		w := &recWriter{}
		paths, err := c.InstallSkills(context.Background(), w, wd, ClaudeSkillsDir, []arp.Skill{{Name: "sd-review", SHA256: d}})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{".claude/skills/sd-review/SKILL.md", ".claude/skills/sd-review/scripts/run.sh"}
		if !slices.Equal(paths, want) {
			t.Fatalf("paths %v", paths)
		}
		if w.files[1].Mode != 0o755 { // setuid stripped
			t.Fatalf("mode %v", w.files[1].Mode)
		}
	}
	if f.calls.Load() != 1 {
		t.Fatalf("fetched %d times, want 1 (cache by digest)", f.calls.Load())
	}
}

func TestInstallSkillsIntoInjector(t *testing.T) {
	arch := tgz(t, entry{name: "SKILL.md", body: "# root skill"})
	d := digest(arch)
	c, _ := NewCache(t.TempDir(), &fakeFetcher{blobs: map[string][]byte{d: arch}}, DefaultLimits)
	wd := t.TempDir()
	in, err := inject.Open(context.Background(), wd, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InstallSkills(context.Background(), in, wd, ClaudeSkillsDir, []arp.Skill{{Name: "a", SHA256: d}}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(wd, ".claude/skills/a/SKILL.md")); string(b) != "# root skill" {
		t.Fatalf("installed %q", b)
	}
	// A skill dir that already exists (the repo's own) is never overwritten.
	if _, err := c.InstallSkills(context.Background(), in, wd, ClaudeSkillsDir, []arp.Skill{{Name: "a", SHA256: d}}); err == nil {
		t.Fatal("overwrote an existing skill dir")
	}
	if err := in.Withdraw(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wd, ".claude")); !os.IsNotExist(err) {
		t.Fatal("skills not withdrawn")
	}
}

func TestDigestMismatchRejected(t *testing.T) {
	good := tgz(t, entry{name: "SKILL.md", body: "x"})
	evil := tgz(t, entry{name: "SKILL.md", body: "evil"})
	d := digest(good)
	dir := t.TempDir()
	c, _ := NewCache(dir, &fakeFetcher{blobs: map[string][]byte{d: evil}}, DefaultLimits)
	if _, err := c.Archive(context.Background(), d); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("err %v", err)
	}
	if des, _ := os.ReadDir(dir); len(des) != 0 {
		t.Fatalf("mismatched download left in cache: %v", des)
	}
	// A tampered cache entry is re-fetched, not trusted.
	_ = os.WriteFile(filepath.Join(dir, d+".tar.gz"), evil, 0o600)
	c2, _ := NewCache(dir, &fakeFetcher{blobs: map[string][]byte{d: good}}, DefaultLimits)
	p, err := c2.Archive(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); !bytes.Equal(b, good) {
		t.Fatal("tampered cache entry used")
	}
	for _, bad := range []string{"../../etc/passwd", strings.Repeat("A", 64), "abc"} {
		if _, err := c.Archive(context.Background(), bad); err == nil {
			t.Errorf("digest %q accepted", bad)
		}
	}
}

func TestUnpackRejectsAttacks(t *testing.T) {
	small := Limits{MaxArchiveBytes: 1 << 20, MaxTotalBytes: 1000, MaxFileBytes: 600, MaxEntries: 5}
	for name, entries := range map[string][]entry{
		"absolute":      {{name: "/etc/passwd", body: "x"}},
		"dotdot":        {{name: "../evil", body: "x"}},
		"nested dotdot": {{name: "a/../../evil", body: "x"}},
		"backslash":     {{name: `..\evil`, body: "x"}},
		"symlink":       {{name: "SKILL.md", body: "x"}, {name: "link", typ: tar.TypeSymlink, linkname: "/etc/passwd"}},
		"inner symlink": {{name: "SKILL.md", body: "x"}, {name: "link", typ: tar.TypeSymlink, linkname: "SKILL.md"}},
		"hardlink":      {{name: "SKILL.md", body: "x"}, {name: "h", typ: tar.TypeLink, linkname: "../../x"}},
		"fifo":          {{name: "p", typ: tar.TypeFifo}},
		"file too big":  {{name: "big", body: strings.Repeat("x", 700)}},
		"total too big": {{name: "a", body: strings.Repeat("x", 500)}, {name: "b", body: strings.Repeat("x", 501)}},
		"too many":      {{name: "1", body: "x"}, {name: "2", body: "x"}, {name: "3", body: "x"}, {name: "4", body: "x"}, {name: "5", body: "x"}, {name: "6", body: "x"}},
		"duplicate":     {{name: "a", body: "x"}, {name: "./a", body: "y"}},
		"file and dir":  {{name: "a", body: "x"}, {name: "a/b", body: "y"}},
		"empty":         {{name: "d/", typ: tar.TypeDir}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Unpack(bytes.NewReader(tgz(t, entries...)), small); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestUnpackGzipBomb(t *testing.T) {
	// 16 MiB of zeros compress to a few KiB: sizes are checked on the
	// decompressed stream, never on the download.
	arch := tgz(t, entry{name: "SKILL.md", body: strings.Repeat("\x00", 16<<20)})
	if len(arch) > 64<<10 {
		t.Fatalf("archive not small: %d", len(arch))
	}
	lim := Limits{MaxArchiveBytes: 1 << 20, MaxTotalBytes: 1 << 20, MaxFileBytes: 1 << 20, MaxEntries: 10}
	if _, err := Unpack(bytes.NewReader(arch), lim); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("bomb: %v", err)
	}
}

func TestInvalidSkillNames(t *testing.T) {
	c, _ := NewCache(t.TempDir(), &fakeFetcher{}, DefaultLimits)
	for _, n := range []string{"", "..", "../x", "a/b", ".hidden", strings.Repeat("a", 65)} {
		if _, err := c.InstallSkills(context.Background(), &recWriter{}, t.TempDir(), ClaudeSkillsDir, []arp.Skill{{Name: n, SHA256: strings.Repeat("a", 64)}}); err == nil {
			t.Errorf("name %q accepted", n)
		}
	}
}

func TestClaudeMCPConfig(t *testing.T) {
	servers := []arp.MCPServer{
		{Name: "app", Transport: "http", URL: "https://app.example.test/mcp",
			Headers: map[string]string{"Authorization": "Bearer {{run_token}}", "X-Static": "v"}},
		{Name: "docs", Transport: "http", URL: "https://docs.example.test/mcp"},
	}
	data, err := ClaudeMCPConfig(servers, "rnt_secret")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"mcpServers":{"app":{"type":"http","url":"https://app.example.test/mcp","headers":{"Authorization":"Bearer rnt_secret","X-Static":"v"}},"docs":{"type":"http","url":"https://docs.example.test/mcp"}}}`
	if string(data) != want {
		t.Fatalf("got  %s\nwant %s", data, want)
	}
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}

	for name, s := range map[string]arp.MCPServer{
		"placeholder in url":         {Name: "a", Transport: "http", URL: "https://x.test/{{run_token}}"},
		"placeholder in header name": {Name: "a", Transport: "http", URL: "https://x.test", Headers: map[string]string{"{{run_token}}": "v"}},
		"placeholder in name":        {Name: "{{run_token}}", Transport: "http", URL: "https://x.test"},
		"unknown placeholder":        {Name: "a", Transport: "http", URL: "https://x.test", Headers: map[string]string{"X": "{{device_token}}"}},
		"stdio transport":            {Name: "a", Transport: "stdio", URL: "https://x.test"},
		"bad url":                    {Name: "a", Transport: "http", URL: "file:///etc/passwd"},
		"header injection":           {Name: "a", Transport: "http", URL: "https://x.test", Headers: map[string]string{"X": "a\r\nEvil: 1"}},
	} {
		if _, err := ClaudeMCPConfig([]arp.MCPServer{s}, "rnt_secret"); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := ClaudeMCPConfig(servers[:1], ""); err == nil {
		t.Error("placeholder with empty token accepted")
	}
	if _, err := ClaudeMCPConfig([]arp.MCPServer{servers[1], servers[1]}, ""); err == nil {
		t.Error("duplicate name accepted")
	}
}

func TestWriteMCPConfigIsPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".state")
	p, err := WriteMCPConfig(dir, "claude", []byte(`{"mcpServers":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if filepath.Base(p) != "mcp-claude.json" {
		t.Fatal(p)
	}
	// Rewriting (next turn, new run token) keeps it private.
	if _, err := WriteMCPConfig(dir, "claude", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode after rewrite %v", fi.Mode())
	}
}
