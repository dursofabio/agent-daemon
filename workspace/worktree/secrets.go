//go:build unix

package worktree

import (
	"fmt"
	"path"
	"strings"
)

// DefaultSecretPatterns returns the default secret denylist (a fresh copy).
//
// Patterns are path.Match globs on the file's base name, matched without
// regard to case. A pattern starting with "!" is an exception: a name is a
// secret when some positive pattern matches it and no exception does.
//
// The list is short on purpose: it catches the usual credential files, not
// every possible secret.
//   - dotenv files, except the documented templates;
//   - private keys and keystores;
//   - SSH private keys (the .pub halves are fine);
//   - per-user credential files of common tools;
//   - infrastructure variable files (*.tfvars, often hold credentials).
func DefaultSecretPatterns() []string {
	return []string{
		".env", ".env.*",
		"!.env.example", "!.env.sample", "!.env.template", "!.env.dist",
		"*.pem", "*.key", "*.p12", "*.pfx", "*.jks", "*.keystore",
		"id_rsa*", "id_dsa*", "id_ecdsa*", "id_ed25519*", "!*.pub",
		".netrc", ".npmrc", ".pypirc", "credentials.json",
		"*.tfvars",
	}
}

// secretMatcher applies a denylist; the zero value matches nothing.
type secretMatcher struct {
	deny, allow []string
}

// newSecretMatcher compiles patterns: nil means DefaultSecretPatterns, an
// empty slice disables the check. A malformed pattern is an error.
func newSecretMatcher(patterns []string) (secretMatcher, error) {
	if patterns == nil {
		patterns = DefaultSecretPatterns()
	}
	var sm secretMatcher
	for _, p := range patterns {
		p = strings.ToLower(strings.TrimSpace(p))
		neg := strings.HasPrefix(p, "!")
		p = strings.TrimPrefix(p, "!")
		if p == "" {
			continue
		}
		if _, err := path.Match(p, ""); err != nil {
			return secretMatcher{}, fmt.Errorf("worktree: secret pattern %q: %w", p, err)
		}
		if neg {
			sm.allow = append(sm.allow, p)
		} else {
			sm.deny = append(sm.deny, p)
		}
	}
	return sm, nil
}

// match reports whether a slash-separated path names a secret by its base
// name. A trailing "/" (an untracked nested repository) is ignored.
func (sm secretMatcher) match(name string) bool {
	if len(sm.deny) == 0 {
		return false
	}
	base := strings.ToLower(path.Base(strings.TrimSuffix(name, "/")))
	hit := false
	for _, p := range sm.deny {
		if ok, _ := path.Match(p, base); ok {
			hit = true
			break
		}
	}
	if !hit {
		return false
	}
	for _, p := range sm.allow {
		if ok, _ := path.Match(p, base); ok {
			return false
		}
	}
	return true
}

// filter returns the names that are secrets.
func (sm secretMatcher) filter(names []string) []string {
	var out []string
	for _, n := range names {
		if sm.match(n) {
			out = append(out, n)
		}
	}
	return out
}
