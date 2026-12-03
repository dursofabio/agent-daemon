//go:build unix

package worktree

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSecretMatcherDefaults(t *testing.T) {
	t.Parallel()
	sm, err := newSecretMatcher(nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{
		".env": true, "app/.env": true, ".ENV": true, ".env.local": true, ".env.production": true,
		".env.example": false, "cfg/.env.sample": false, ".env.template": false, ".env.dist": false,
		"server.pem": true, "tls/Server.KEY": true, "cert.p12": true, "a.pfx": true, "a.jks": true, "release.keystore": true,
		"id_rsa": true, ".ssh/id_ed25519": true, "id_ecdsa_work": true, "id_rsa.pub": false, "id_ed25519.pub": false,
		".netrc": true, ".npmrc": true, ".pypirc": true, "cloud/credentials.json": true, "prod.tfvars": true,
		"environment.ts": false, "keys.go": false, "README.md": false, "envrc": false, "nested/": false, "creds/": false,
	} {
		if got := sm.match(name); got != want {
			t.Errorf("match(%q) = %v, want %v", name, got, want)
		}
	}
	off, _ := newSecretMatcher([]string{})
	if off.match(".env") {
		t.Fatal("empty pattern list must disable the check")
	}
	if err := CheckSecretPatterns([]string{"[bad"}); err == nil {
		t.Fatal("malformed pattern accepted")
	}
}

func TestSnapshotRefusesSecrets(t *testing.T) {
	t.Parallel()
	t.Run("untracked secrets are listed", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		write(t, filepath.Join(f.repo, ".env"), "TOKEN=x\n")
		write(t, filepath.Join(f.repo, "deploy/server.pem"), "-----BEGIN-----\n")
		write(t, filepath.Join(f.repo, ".env.example"), "TOKEN=\n")
		write(t, filepath.Join(f.repo, "id_rsa.pub"), "ssh-rsa AAA\n")
		write(t, filepath.Join(f.repo, "notes.txt"), "fine\n")
		_, err := f.m.Prepare(bg, f.req("s", "agent/s"))
		var se *SecretError
		if !errors.As(err, &se) || !errors.Is(err, ErrSnapshotSecret) || !errors.Is(err, ErrWorkspace) {
			t.Fatalf("got %v", err)
		}
		slices.Sort(se.Paths)
		if !slices.Equal(se.Paths, []string{".env", "deploy/server.pem"}) {
			t.Fatalf("paths %v", se.Paths)
		}
		if msg := err.Error(); !strings.Contains(msg, ".gitignore") || !strings.Contains(msg, "deploy/server.pem") {
			t.Fatalf("message %q", msg)
		}
		if _, err := os.Stat(filepath.Join(f.wts, "s")); err == nil {
			t.Fatal("worktree created")
		}
		if _, err := testGit.Run(bg, f.repo, "rev-parse", "--verify", "refs/heads/agent/s"); err == nil {
			t.Fatal("branch created")
		}
		// Refused before "git add": the secret never reached the object store.
		blob := git(t, f.repo, "hash-object", ".env")
		if _, err := testGit.Run(bg, f.repo, "cat-file", "-e", blob); err == nil {
			t.Fatal("secret hashed into the user's repository")
		}
	})
	t.Run("ignored and tracked secrets pass", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		write(t, filepath.Join(f.repo, ".gitignore"), "*.log\n.env\n")
		write(t, filepath.Join(f.repo, ".env"), "TOKEN=x\n")
		write(t, filepath.Join(f.repo, "fixtures/test.key"), "not really a key\n")
		git(t, f.repo, "add", "-A")
		git(t, f.repo, "commit", "-q", "-m", "tracked key")
		write(t, filepath.Join(f.repo, "fixtures/test.key"), "edited\n")
		p := mustPrepare(t, f, f.req("s", "agent/s"))
		if got := read(t, filepath.Join(p.Dir, "fixtures/test.key")); got != "edited\n" {
			t.Fatalf("tracked file: %q", got)
		}
		if _, err := os.Stat(filepath.Join(p.Dir, ".env")); err == nil {
			t.Fatal("ignored .env copied")
		}
	})
	t.Run("empty pattern list disables the check", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.m = newManager(Config{SecretPatterns: []string{}})
		write(t, filepath.Join(f.repo, ".env"), "TOKEN=x\n")
		p := mustPrepare(t, f, f.req("s", "agent/s"))
		if got := read(t, filepath.Join(p.Dir, ".env")); got != "TOKEN=x\n" {
			t.Fatalf("%q", got)
		}
	})
	t.Run("custom patterns", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.m = newManager(Config{SecretPatterns: []string{"*.secret"}})
		write(t, filepath.Join(f.repo, ".env"), "TOKEN=x\n") // not in the custom list
		write(t, filepath.Join(f.repo, "x.SECRET"), "s\n")
		_, err := f.m.Prepare(bg, f.req("s", "agent/s"))
		var se *SecretError
		if !errors.As(err, &se) || !slices.Equal(se.Paths, []string{"x.SECRET"}) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("malformed patterns fail prepare", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.m = newManager(Config{SecretPatterns: []string{"[bad"}})
		if _, err := f.m.Prepare(bg, f.req("s", "agent/s")); err == nil || !errors.Is(err, ErrWorkspace) {
			t.Fatalf("got %v", err)
		}
	})
}

// Files the agent created that look like secrets never reach the branch,
// untracked or staged; the rest is auto-committed and the secrets are kept
// in a local leftovers commit on top of it.
func TestFinalizeKeepsSecretsOffTheBranch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := mustPrepare(t, f, f.req("fs", "agent/fs"))
	write(t, filepath.Join(p.Dir, "a.txt"), "agent work\n")
	write(t, filepath.Join(p.Dir, ".env"), "TOKEN=agent\n")
	write(t, filepath.Join(p.Dir, "certs/dev.pem"), "pem\n")
	git(t, p.Dir, "add", "certs/dev.pem") // staged, not committed
	write(t, filepath.Join(p.Dir, ".env.example"), "TOKEN=\n")
	res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/fs", AutoCommit: true, LeftoversKey: "run-s"})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(res.Secrets)
	if !slices.Equal(res.Secrets, []string{".env", "certs/dev.pem"}) || res.AutoCommit == "" || res.OverLimit {
		t.Fatalf("%+v", res)
	}
	files := git(t, f.repo, "diff", "--name-status", res.Baseline, res.Head)
	if files != "A\t.env.example\nM\ta.txt" {
		t.Fatalf("branch diff:\n%s", files)
	}
	if res.LeftoversRef != RefLeftovers+"agent/fs/run-s" || git(t, f.repo, "rev-parse", res.Leftovers+"^") != res.AutoCommit {
		t.Fatalf("leftovers %+v", res)
	}
	if got := git(t, f.repo, "diff", "--name-only", res.AutoCommit, res.Leftovers); got != ".env\ncerts/dev.pem" {
		t.Fatalf("leftovers diff: %q", got)
	}
	// The files stay in the worktree, untracked.
	if st := git(t, p.Dir, "status", "--porcelain"); st != "?? .env\n?? certs/" {
		t.Fatalf("status: %q", st)
	}

	// Only secrets left: no auto-commit, just leftovers on the branch head.
	res2, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/fs", AutoCommit: true, LeftoversKey: "run-s2"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.AutoCommit != "" || res2.Head != res.Head || len(res2.Secrets) != 2 || git(t, f.repo, "rev-parse", res2.Leftovers+"^") != res.Head {
		t.Fatalf("%+v", res2)
	}
}

func TestFinalizeOverLimitGoesToLeftovers(t *testing.T) {
	t.Parallel()
	t.Run("files", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.m = newManager(Config{MaxUntrackedFiles: 2})
		p := mustPrepare(t, f, f.req("ol", "agent/ol"))
		write(t, filepath.Join(p.Dir, "a.txt"), "changed\n")
		for _, n := range []string{"n1", "n2"} {
			write(t, filepath.Join(p.Dir, n), n)
		}
		for _, d := range []string{"b.txt", "sub/s.txt"} { // deletions do not count
			if err := os.Remove(filepath.Join(p.Dir, d)); err != nil {
				t.Fatal(err)
			}
		}
		res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/ol", AutoCommit: true, LeftoversKey: "run-o"})
		if err != nil {
			t.Fatal(err)
		}
		if !res.OverLimit || !strings.Contains(res.OverLimitReason, "3 files") || res.AutoCommit != "" || res.Head != p.Baseline || res.HasWork {
			t.Fatalf("%+v", res)
		}
		if got := git(t, f.repo, "diff", "--name-status", p.Baseline, res.Leftovers); got != "M\ta.txt\nD\tb.txt\nA\tn1\nA\tn2\nD\tsub/s.txt" {
			t.Fatalf("leftovers diff:\n%s", got)
		}
	})
	t.Run("bytes", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.m = newManager(Config{MaxUntrackedBytes: 10})
		p := mustPrepare(t, f, f.req("ol", "agent/ol"))
		write(t, filepath.Join(p.Dir, "big.bin"), strings.Repeat("x", 11))
		res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/ol", AutoCommit: true})
		if err != nil {
			t.Fatal(err)
		}
		if !res.OverLimit || !strings.Contains(res.OverLimitReason, "11 bytes") || res.AutoCommit != "" || res.LeftoversRef == "" {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("within limits", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.m = newManager(Config{MaxUntrackedFiles: 2, MaxUntrackedBytes: 10})
		p := mustPrepare(t, f, f.req("ol", "agent/ol"))
		write(t, filepath.Join(p.Dir, "n1"), "0123456789")
		res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/ol", AutoCommit: true})
		if err != nil {
			t.Fatal(err)
		}
		if res.OverLimit || res.AutoCommit == "" || res.LeftoversRef != "" {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("leftovers mode reports no limit", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.m = newManager(Config{MaxUntrackedFiles: 1})
		p := mustPrepare(t, f, f.req("ol", "agent/ol"))
		write(t, filepath.Join(p.Dir, "n1"), "1")
		write(t, filepath.Join(p.Dir, "n2"), "2")
		res, err := f.m.Finalize(bg, FinalizeRequest{Dir: p.Dir, Branch: "agent/ol"})
		if err != nil {
			t.Fatal(err)
		}
		if res.OverLimit || res.LeftoversRef == "" {
			t.Fatalf("%+v", res)
		}
	})
}
