// Package redact removes secrets from text and JSON before they leave the
// daemon (ARP v1, README §8 and §12).
//
// Redaction is best effort and pattern based: it targets well-known
// credential shapes (cloud access key ids, PEM private keys, "sk-" API keys,
// prefixed tokens such as "<host>_pat_…", "xapp-…" or "sk_live_…", JWTs,
// Bearer/Basic credentials, ARP device and run tokens, connection
// strings with a password, sensitive KEY=value assignments). The server
// re-applies its own redaction before storing, so false negatives are
// tolerated; false positives are kept rare on purpose (numbers, UUIDs, git
// SHAs and plain prose are left alone).
//
// Every redacted secret is replaced by Mask. Where a pattern has a harmless
// prefix (the key of a KEY=value pair, the scheme and user of a connection
// string, the word "Bearer") the prefix is kept so the output stays readable.
package redact

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

// Mask replaces every redacted secret.
const Mask = "[REDACTED]"

type rule struct {
	re *regexp.Regexp
	// repl is a regexp replacement template; empty means "replace the whole
	// match with Mask".
	repl string
	// hint is a cheap precondition: the rule is skipped when it is false.
	hint func(string) bool
	// assign marks the KEY=value rule, whose value is masked selectively.
	assign bool
}

func contains(subs ...string) func(string) bool {
	return func(s string) bool {
		for _, x := range subs {
			if strings.Contains(s, x) {
				return true
			}
		}
		return false
	}
}

func containsFold(subs ...string) func(string) bool {
	return func(s string) bool {
		for _, x := range subs {
			if indexFold(s, x) {
				return true
			}
		}
		return false
	}
}

// indexFold reports whether s contains the ASCII word w, ignoring case.
func indexFold(s, w string) bool {
	first := w[0] | 0x20
	for i := 0; i+len(w) <= len(s); i++ {
		if s[i]|0x20 == first && strings.EqualFold(s[i:i+len(w)], w) {
			return true
		}
	}
	return false
}

// sensitiveKey matches identifiers that name a secret. It is anchored at the
// end so that "max_tokens" or "token_count" are not treated as secrets while
// "REPO_TOKEN", "db_password" and "client_secret" are.
const sensitiveKey = `(?:passw(?:or)?d|passphrase|secret|secret[_-]?key|token|api[_-]?key|access[_-]?key|private[_-]?key|account[_-]?key|credentials?|auth|authorization|cookie|session[_-]?key|signing[_-]?key|encryption[_-]?key)`

var sensitiveKeyRe = regexp.MustCompile(`(?i)` + sensitiveKey + `$`)

var rules = []rule{
	// PEM private keys, including a block whose END line is missing
	// (truncated output).
	{re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(?s:.*?)(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|\z)`), hint: contains("-----BEGIN ")},
	// Connection strings with credentials: scheme://user:password@host.
	{re: regexp.MustCompile(`\b([a-zA-Z][a-zA-Z0-9+.\-]*://[^\s:/@'"]*:)[^\s@/'"]+@`), repl: `${1}` + Mask + `@`, hint: contains("://")},
	// Authorization schemes.
	{re: regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/\-]{8,}=*`), repl: `${1} ` + Mask, hint: containsFold("bearer", "basic")},
	// JWT (header.payload.signature, both JSON parts start with "eyJ").
	{re: regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{8,}\.eyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}`), hint: contains("eyJ")},
	// ARP device and run tokens.
	{re: regexp.MustCompile(`\b(?:dvt|rnt)_[A-Za-z0-9_\-]{8,}`), hint: contains("dvt_", "rnt_")},
	// "sk-" style API keys (including sk-<project>-… variants).
	{re: regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{20,}`), hint: contains("sk-")},
	// Cloud access key ids (20 chars, fixed 4-letter prefixes).
	{re: regexp.MustCompile(`\b(?:AKIA|ASIA|ABIA|ACCA|AGPA|AIDA|AROA|AIPA|ANPA|ANVA)[A-Z0-9]{16}\b`)},
	// Cloud API keys with the "AIza" prefix. No trailing \b: the key
	// alphabet includes "-", so a key ending with it has no word boundary
	// after it.
	{re: regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{35}`), hint: contains("AIza")},
	// Source-hosting personal access tokens and chat-app tokens (bot, user,
	// app-level and refresh shapes: "xox?-", "xapp-").
	{re: regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{30,}|glpat-[A-Za-z0-9_\-]{20,}|xox[a-z]-[A-Za-z0-9\-]{10,}|xapp-[A-Za-z0-9\-]{10,})`), hint: contains("_", "-")},
	// Prefixed fine-grained personal access tokens: "<host>_pat_" followed
	// by a long random tail.
	{re: regexp.MustCompile(`\b[a-z]{2,16}_pat_[A-Za-z0-9_]{30,}`), hint: contains("_pat_")},
	// Payment-style secret and restricted keys for live mode: "sk_live_",
	// "rk_live_".
	{re: regexp.MustCompile(`\b[rs]k_live_[A-Za-z0-9]{16,}`), hint: contains("k_live_")},
	// Sensitive KEY=value / KEY: value / "key": "value" assignments. Only
	// the value is replaced; the key (and any prefix such as "DB_" in
	// "DB_PASSWORD") stays. The keyword must be followed directly by the
	// separator, so "max_tokens=100" does not match. Values may be quoted.
	{
		re:     regexp.MustCompile(`(?i)(` + sensitiveKey + `["']?\s*(?:=|:)\s*)("[^"\n]*"|'[^'\n]*'|[^\s"',;&}]+)`),
		hint:   contains("=", ":"),
		assign: true,
	},
}

// String returns s with every recognized secret replaced by Mask.
func String(s string) string {
	if s == "" {
		return s
	}
	for _, r := range rules {
		if r.hint != nil && !r.hint(s) {
			continue
		}
		switch {
		case r.assign:
			s = r.re.ReplaceAllStringFunc(s, maskAssignment(r.re))
		case r.repl == "":
			s = r.re.ReplaceAllLiteralString(s, Mask)
		default:
			s = r.re.ReplaceAllString(s, r.repl)
		}
	}
	return s
}

// maskAssignment keeps the key and separator of a KEY=value match and masks
// the value, preserving its quotes. A value that is already Mask, or that is
// a bare number or boolean, is left alone ("max_retries_token: 3" style
// false positives are cheap to avoid).
func maskAssignment(re *regexp.Regexp) func(string) string {
	return func(m string) string {
		sub := re.FindStringSubmatch(m)
		if len(sub) < 3 {
			return m
		}
		key, val := sub[1], sub[2]
		inner := strings.Trim(val, `"'`)
		if inner == "" || inner == Mask || isPlainScalar(inner) {
			return m
		}
		if q := val[0]; q == '"' || q == '\'' {
			return key + string(q) + Mask + string(q)
		}
		return key + Mask
	}
}

func isPlainScalar(s string) bool {
	switch strings.ToLower(s) {
	case "true", "false", "null", "none", "nil",
		// The credential after an auth scheme is handled by its own rule.
		"bearer", "basic":
		return true
	}
	for _, c := range s {
		if (c < '0' || c > '9') && c != '.' && c != '-' {
			return false
		}
	}
	return true
}

// IsSensitiveKey reports whether a JSON object key or variable name names a
// secret (e.g. "password", "API_KEY", "client_secret"; not "max_tokens").
func IsSensitiveKey(k string) bool {
	return sensitiveKeyRe.MatchString(strings.TrimSpace(k))
}

// JSON redacts a JSON document (typically a tool input). Values of sensitive
// keys are replaced by Mask whatever their type, except objects and arrays,
// which are walked; every other string goes through String. Numbers keep
// their exact representation. If raw is not valid JSON, it is redacted as
// text and returned as a JSON string.
func JSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return marshal(String(string(raw)))
	}
	return marshal(walk(v))
}

// Value redacts an already decoded JSON value (as produced by
// encoding/json into any) and returns the redacted copy.
func Value(v any) any { return walk(v) }

func walk(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if IsSensitiveKey(k) {
				switch val.(type) {
				case map[string]any, []any:
					out[k] = walk(val)
				case nil, bool:
					out[k] = val
				default:
					out[k] = Mask
				}
				continue
			}
			out[k] = walk(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = walk(val)
		}
		return out
	case string:
		return String(t)
	default:
		return v
	}
}

func marshal(v any) json.RawMessage {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return json.RawMessage(`"` + Mask + `"`)
	}
	return json.RawMessage(bytes.TrimRight(buf.Bytes(), "\n"))
}
