package assets

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/workspace/layout"
)

var (
	mcpNameRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	headerNameRe = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
)

// claudeServer is one entry of Claude Code's mcpServers map.
type claudeServer struct {
	Type    string            `json:"type"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

// ClaudeMCPConfig builds Claude Code's MCP config from the assignment's
// servers:
//
//	{"mcpServers": {"<name>": {"type": "http", "url": "...", "headers": {...}}}}
//
// {{run_token}} is the only placeholder (README §6.5) and it is substituted
// only inside header values. A placeholder anywhere else (name, URL, header
// name), or any other {{...}}, is an error, as is a transport other than
// http (stdio would let the server start local processes). The output is
// deterministic (map keys are sorted).
func ClaudeMCPConfig(servers []arp.MCPServer, runToken string) ([]byte, error) {
	out := map[string]claudeServer{}
	for _, s := range servers {
		srv, err := resolveServer(s, runToken)
		if err != nil {
			return nil, err
		}
		if _, dup := out[s.Name]; dup {
			return nil, fmt.Errorf("assets: MCP server %q listed twice", s.Name)
		}
		out[s.Name] = srv
	}
	return json.Marshal(map[string]any{"mcpServers": out})
}

func resolveServer(s arp.MCPServer, runToken string) (claudeServer, error) {
	if !mcpNameRe.MatchString(s.Name) {
		return claudeServer{}, fmt.Errorf("assets: invalid MCP server name %q", s.Name)
	}
	if s.Transport != "http" { // the only transport of ARP v1 (openapi enum)
		return claudeServer{}, fmt.Errorf("assets: MCP server %q: unsupported transport %q", s.Name, s.Transport)
	}
	if strings.Contains(s.URL, "{{") {
		return claudeServer{}, fmt.Errorf("assets: MCP server %q: placeholders are allowed only in headers", s.Name)
	}
	u, err := url.Parse(s.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return claudeServer{}, fmt.Errorf("assets: MCP server %q: invalid URL", s.Name)
	}
	srv := claudeServer{Type: "http", URL: s.URL}
	if len(s.Headers) > 0 {
		srv.Headers = map[string]string{}
	}
	for k, v := range s.Headers {
		if !headerNameRe.MatchString(k) {
			return claudeServer{}, fmt.Errorf("assets: MCP server %q: invalid header name %q", s.Name, k)
		}
		if strings.Contains(v, arp.RunTokenPlaceholder) {
			if runToken == "" || strings.ContainsAny(runToken, "\r\n{}") {
				return claudeServer{}, errors.New("assets: run token missing or malformed")
			}
			v = strings.ReplaceAll(v, arp.RunTokenPlaceholder, runToken)
		}
		if strings.Contains(v, "{{") {
			return claudeServer{}, fmt.Errorf("assets: MCP server %q: header %q: unknown placeholder", s.Name, k)
		}
		if strings.ContainsAny(v, "\r\n") {
			return claudeServer{}, fmt.Errorf("assets: MCP server %q: header %q contains a line break", s.Name, k)
		}
		srv.Headers[k] = v
	}
	return srv, nil
}

// WriteMCPConfig writes a provider MCP config into dir (the run folder's
// private state dir, never the workdir) as mcp-<provider>.json with mode 0600,
// and returns its path for drivers.RunSpec.MCPConfigFile. The config carries
// the run token, so it never goes through argv (README §12).
func WriteMCPConfig(dir, provider string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("assets: %w", err)
	}
	p := filepath.Join(dir, "mcp-"+layout.Sanitize(provider)+".json")
	// The temp file is created 0600, so the token is never readable by others.
	if err := layout.WriteFileAtomic(p, data, 0o600); err != nil {
		return "", fmt.Errorf("assets: write MCP config: %w", err)
	}
	return p, nil
}
