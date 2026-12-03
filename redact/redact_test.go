package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestString(t *testing.T) {
	jwt := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA0Z3VS5JJcds3xfn\n-----END RSA PRIVATE KEY-----"
	tests := []struct {
		name, in, want string
	}{
		{"cloud access key id", "id=AKIAIOSFODNN7EXAMPLE ok", "id=" + Mask + " ok"},
		{"cloud api key", "key AIzaSyA-1234567890abcdefghijklmnopqrstu end", "key " + Mask + " end"},
		{"pem block", "before\n" + pem + "\nafter", "before\n" + Mask + "\nafter"},
		{"pem without end", "x " + "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXk", "x " + Mask},
		{"sk key", "use sk-test-abcdefghijklmnopqrstuvwxyz now", "use " + Mask + " now"},
		{"jwt", "token " + jwt, "token " + Mask},
		{"bearer header", "Authorization: Bearer abcdef0123456789xyz", "Authorization: Bearer " + Mask},
		{"basic header", "authorization: basic dXNlcjpwYXNzd29yZA==", "authorization: basic " + Mask},
		{"device token", "dvt_0123456789abcdef", Mask},
		{"run token", "ARP_RUN_TOKEN is rnt_AbCdEf0123456789", "ARP_RUN_TOKEN is " + Mask},
		{"connection string", "sql://admin:hunter2@db.local:5432/app", "sql://admin:" + Mask + "@db.local:5432/app"},
		{"connection string no user", "kv://:s3cr3t@cache:6379", "kv://:" + Mask + "@cache:6379"},
		{"env password", "DB_PASSWORD=hunter2 ./run", "DB_PASSWORD=" + Mask + " ./run"},
		{"env api key", "export SERVICE_API_KEY=abc123", "export SERVICE_API_KEY=" + Mask},
		{"quoted value", `client_secret = "s3cr3t value"`, `client_secret = "` + Mask + `"`},
		{"json in text", `{"password": "hunter2", "user": "bob"}`, `{"password": "` + Mask + `", "user": "bob"}`},
		{"query string", "https://x/cb?access_token=abc123&state=1", "https://x/cb?access_token=" + Mask + "&state=1"},
		{"source host token", "gh" + "p_0123456789abcdefghijklmnopqrstuvwxyz", Mask},
		// Prefixed tokens. Fixtures are split by concatenation so that secret
		// scanners don't mistake these fake values for real credentials.
		{"cloud api key ending with dash", "key=AI" + "zaSyA1234567890abcdefghijklmnopqrstu- end", "key=" + Mask + " end"},
		{"cloud api key ending with dash in quotes", `"AI` + `zaSyA1234567890abcdefghijklmnopqrst--"`, `"` + Mask + `"`},
		{"fine-grained pat", "token host_pa" + "t_11ABCDEFG0123456789abc_DefGhiJklMnoPqrStuVwxYz0123456789 ok", "token " + Mask + " ok"},
		{"chat app-level token", "xa" + "pp-1-A0123456789-1234567890123-abcdef0123456789", Mask},
		{"chat refresh token", "refresh xo" + "xe-1-My0xLTEyMzQ1Njc4OTAtMTIzNDU2 end", "refresh " + Mask + " end"},
		{"chat bot token", "xo" + "xb-1234567890-0987654321-AbCdEfGhIjKlMnOp", Mask},
		{"live secret key", "pay with sk" + "_live_51Hx0123456789abcdefGHIJ now", "pay with " + Mask + " now"},
		{"live restricted key", "rk" + "_live_0123456789abcdefABCDEF", Mask},

		// Prefixed-token false positives.
		{"live view identifier", "task_live_view and desk_live_mode", "task_live_view and desk_live_mode"},
		{"short live suffix", "sk_live_short", "sk_live_short"},
		{"xapply word", "run xapply-patch --dry-run", "run xapply-patch --dry-run"},
		{"short pat identifier", "use the my_pat_name helper", "use the my_pat_name helper"},
		{"pat inside identifier", "func Xhost_pat_handler()", "func Xhost_pat_handler()"},
		{"aiza prose", "AIzaShort-text", "AIzaShort-text"},

		// False positives that must stay untouched.
		{"max tokens", "max_tokens=100 token_count=5", "max_tokens=100 token_count=5"},
		{"numeric value", "retry_token=3", "retry_token=3"},
		{"uuid", "run 01934f6e-7a1b-7c3d-9e8f-0a1b2c3d4e5f", "run 01934f6e-7a1b-7c3d-9e8f-0a1b2c3d4e5f"},
		{"git sha", "commit 3f786850e387550fdab836ed7e6dc881de23001b", "commit 3f786850e387550fdab836ed7e6dc881de23001b"},
		{"prose", "the task-list is risk-free; author: me", "the task-list is risk-free; author: me"},
		{"pwd is a directory", "PWD=/home/dev/project", "PWD=/home/dev/project"},
		{"url without password", "https://user@example.com/path", "https://user@example.com/path"},
		{"short bearer word", "the bearer of news", "the bearer of news"},
		{"boolean", "use_auth: true", "use_auth: true"},
		{"empty", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := String(tc.in); got != tc.want {
				t.Errorf("String(%q)\n got %q\nwant %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestIsSensitiveKey(t *testing.T) {
	for k, want := range map[string]bool{
		"password": true, "API_KEY": true, "apiKey": true, "client_secret": true,
		"Authorization": true, "REPO_TOKEN": true, "credentials": true,
		"max_tokens": false, "token_count": false, "path": false, "author": false, "PWD": false,
	} {
		if got := IsSensitiveKey(k); got != want {
			t.Errorf("IsSensitiveKey(%q) = %v, want %v", k, got, want)
		}
	}
}

func TestJSON(t *testing.T) {
	in := `{"command":"curl -H 'Authorization: Bearer abcdefghijkl12345' https://x","env":{"API_KEY":"abc","PORT":8080},` +
		`"password":12345,"n":12345678901234567890,"nested":[{"token":"t0k3n"}],"html":"<a&b>","flag":null}`
	got := JSON(json.RawMessage(in))
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("invalid JSON %s: %v", got, err)
	}
	s := string(got)
	for _, leak := range []string{"abcdefghijkl12345", `"abc"`, "t0k3n", "12345,"} {
		if strings.Contains(s, leak) {
			t.Errorf("leaked %q in %s", leak, s)
		}
	}
	for _, keep := range []string{`"PORT":8080`, `"n":12345678901234567890`, `"html":"<a&b>"`, `"flag":null`, `Bearer ` + Mask} {
		if !strings.Contains(s, keep) {
			t.Errorf("missing %q in %s", keep, s)
		}
	}
}

func TestJSONInvalid(t *testing.T) {
	got := JSON(json.RawMessage(`not json password=hunter2`))
	var s string
	if err := json.Unmarshal(got, &s); err != nil {
		t.Fatalf("want JSON string, got %s", got)
	}
	if strings.Contains(s, "hunter2") {
		t.Errorf("leak: %q", s)
	}
	if JSON(nil) != nil {
		t.Errorf("nil input must stay nil")
	}
}
