package fakeboard

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/dursofabio/agent-daemon/arp"
)

// Handler returns the HTTP handler. Mount it at the origin: every route lives
// under arp.BasePath.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Patterns are built from the arp path helpers, replacing a placeholder
	// id with a ServeMux wildcard.
	const ph = "__id__"
	pat := func(method string, build func(string) string, wildcard string) string {
		return method + " " + strings.Replace(build(ph), ph, "{"+wildcard+"}", 1)
	}
	static := func(p string) func(string) string { return func(string) string { return p } }

	mux.HandleFunc(pat("POST", static(arp.PathPairExchange), ""), s.handlePairExchange)
	mux.HandleFunc(pat("POST", static(arp.PathTokensRenew), ""), s.daemonAuth(s.handleRenew))
	mux.HandleFunc(pat("POST", static(arp.PathTokensRevoke), ""), s.daemonAuth(s.handleRevoke))
	mux.HandleFunc(pat("POST", static(arp.PathDaemonsRegister), ""), s.daemonAuth(s.handleRegister))

	mux.HandleFunc(pat("POST", arp.PathHeartbeat, "daemonID"), s.daemonAuth(s.ownDaemon(s.handleHeartbeat)))
	mux.HandleFunc(pat("POST", arp.PathRecoverOrphans, "daemonID"), s.daemonAuth(s.ownDaemon(s.handleRecoverOrphans)))
	mux.HandleFunc(pat("POST", arp.PathDeregister, "daemonID"), s.daemonAuth(s.ownDaemon(s.handleDeregister)))
	mux.HandleFunc(pat("POST", arp.PathClaim, "daemonID"), s.daemonAuth(s.ownDaemon(s.handleClaim)))
	mux.HandleFunc(pat("GET", arp.PathWake, "daemonID"), s.daemonAuth(s.ownDaemon(s.handleWake)))

	mux.HandleFunc(pat("POST", arp.PathPrepareLease, "runID"), s.daemonAuth(s.handlePrepareLease))
	mux.HandleFunc(pat("POST", arp.PathStart, "runID"), s.daemonAuth(s.handleStart))
	mux.HandleFunc(pat("GET", arp.PathStatus, "runID"), s.daemonAuth(s.handleStatus))
	mux.HandleFunc(pat("POST", arp.PathEvents, "runID"), s.daemonAuth(s.handlePostEvents))
	mux.HandleFunc(pat("GET", arp.PathEvents, "runID"), s.daemonAuth(s.handleGetEvents))
	mux.HandleFunc(pat("PUT", arp.PathUsage, "runID"), s.daemonAuth(s.handleUsage))
	mux.HandleFunc(pat("PUT", arp.PathSession, "runID"), s.daemonAuth(s.handleSession))
	mux.HandleFunc(pat("POST", arp.PathComplete, "runID"), s.daemonAuth(s.handleComplete))
	mux.HandleFunc(pat("POST", arp.PathFail, "runID"), s.daemonAuth(s.handleFail))
	mux.HandleFunc(pat("POST", arp.PathCancelAck, "runID"), s.daemonAuth(s.handleCancelAck))
	mux.HandleFunc(pat("GET", arp.PathSelf, "runID"), s.handleSelf)
	mux.HandleFunc(pat("GET", arp.PathSkill, "sha256"), s.daemonAuth(s.handleSkill))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f, ok := s.takeFault(r); ok {
			if f.raw {
				if f.contentType != "" {
					w.Header().Set("Content-Type", f.contentType)
				}
				w.WriteHeader(f.status)
				_, _ = io.WriteString(w, f.body)
				return
			}
			if f.status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "1")
			}
			writeProblem(w, f.status, f.code, "injected fault")
			return
		}
		// Unknown routes and wrong methods answer with problem documents too.
		if _, pattern := mux.Handler(r); pattern == "" {
			writeProblem(w, http.StatusNotFound, arp.CodeNotFound, "no such endpoint")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// ---- responses ----

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeProblem(w http.ResponseWriter, status int, code arp.ErrorCode, detail string) {
	w.Header().Set("Content-Type", arp.ProblemContentType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(arp.Problem{
		Type:   "about:blank",
		Title:  http.StatusText(status),
		Status: status,
		Detail: detail,
		Code:   code,
	})
}

// httpError is returned by handler logic run under the lock and written
// after it is released.
type httpError struct {
	status int
	code   arp.ErrorCode
	detail string
}

func (e *httpError) Error() string { return string(e.code) + ": " + e.detail }

func errBadRequest(detail string) *httpError {
	return &httpError{http.StatusBadRequest, arp.CodeInvalidRequest, detail}
}
func errNotFound(detail string) *httpError {
	return &httpError{http.StatusNotFound, arp.CodeNotFound, detail}
}
func errStale() *httpError {
	return &httpError{http.StatusConflict, arp.CodeStaleDispatch, "dispatch token superseded"}
}
func errTransition(detail string) *httpError {
	return &httpError{http.StatusConflict, arp.CodeInvalidTransition, detail}
}
func errForbidden(detail string) *httpError {
	return &httpError{http.StatusForbidden, arp.CodeForbidden, detail}
}
func errNotOwned(detail string) *httpError {
	return &httpError{http.StatusForbidden, arp.CodeRuntimeNotOwned, detail}
}

func writeErr(w http.ResponseWriter, err *httpError) {
	writeProblem(w, err.status, err.code, err.detail)
}

// ---- request decoding (README §3: NUL bytes are stripped everywhere) ----

const maxBody = arp.MaxEventBatchBytes + 64<<10

// decode reads a JSON body, removes NUL characters from every string and
// object key at any depth, then decodes the result into v. A NUL can only
// reach a JSON string as the \u0000 escape, so byte replacement on the raw
// body would not work.
func decode(r *http.Request, v any) *httpError {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return errBadRequest("cannot read body")
	}
	if len(body) > maxBody {
		return errBadRequest("body too large")
	}
	return decodeBytes(body, v)
}

func decodeBytes(body []byte, v any) *httpError {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return errBadRequest("malformed JSON: " + err.Error())
	}
	if _, ok := generic.(map[string]any); !ok {
		return errBadRequest("body must be a JSON object")
	}
	clean, err := json.Marshal(stripNUL(generic))
	if err != nil {
		return errBadRequest("malformed JSON")
	}
	if err := json.Unmarshal(clean, v); err != nil {
		return errBadRequest("invalid payload: " + err.Error())
	}
	return nil
}

func stripNUL(v any) any {
	switch t := v.(type) {
	case string:
		return strings.ReplaceAll(t, "\x00", "")
	case []any:
		for i := range t {
			t[i] = stripNUL(t[i])
		}
		return t
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[strings.ReplaceAll(k, "\x00", "")] = stripNUL(val)
		}
		return out
	}
	return v
}

// ---- authentication (README §3, §4, §7, §12.3: identity only from the token) ----

type ctxDaemon struct {
	daemonID string
	token    string // hash
}

type daemonHandler func(w http.ResponseWriter, r *http.Request, who ctxDaemon)

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if len(h) <= len(p) || !strings.EqualFold(h[:len(p)], p) {
		return "", false
	}
	return strings.TrimSpace(h[len(p):]), true
}

// requireDaemonHeaders enforces README §3: every daemon request carries
// ARP-Client and ARP-Capabilities.
func requireDaemonHeaders(r *http.Request) *httpError {
	if strings.TrimSpace(r.Header.Get(arp.HeaderClient)) == "" {
		return errBadRequest("missing " + arp.HeaderClient + " header")
	}
	if _, ok := r.Header[http.CanonicalHeaderKey(arp.HeaderCapabilities)]; !ok {
		return errBadRequest("missing " + arp.HeaderCapabilities + " header")
	}
	return nil
}

func parseCaps(r *http.Request) []string {
	return strings.Fields(r.Header.Get(arp.HeaderCapabilities))
}

// daemonAuth authenticates a device token and checks the mandatory headers.
func (s *Server) daemonAuth(next daemonHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, herr := s.authDevice(r)
		if herr != nil {
			writeErr(w, herr)
			return
		}
		if herr := requireDaemonHeaders(r); herr != nil {
			writeErr(w, herr)
			return
		}
		next(w, r, who)
	}
}

func (s *Server) authDevice(r *http.Request) (ctxDaemon, *httpError) {
	tok, ok := bearer(r)
	if !ok || !strings.HasPrefix(tok, arp.DeviceTokenPrefix) {
		return ctxDaemon{}, &httpError{http.StatusUnauthorized, arp.CodeTokenInvalid, "device token required"}
	}
	h := hashToken(tok)
	s.mu.Lock()
	defer s.mu.Unlock()
	dt, ok := s.deviceTokens[h]
	if !ok || dt.revoked {
		return ctxDaemon{}, &httpError{http.StatusUnauthorized, arp.CodeTokenInvalid, "unknown or revoked device token"}
	}
	if !s.now().Before(dt.expiresAt) {
		return ctxDaemon{}, &httpError{http.StatusUnauthorized, arp.CodeTokenExpired, "device token expired"}
	}
	return ctxDaemon{daemonID: dt.daemonID, token: h}, nil
}

// ownDaemon rejects a path daemon id different from the token's daemon.
func (s *Server) ownDaemon(next daemonHandler) daemonHandler {
	return func(w http.ResponseWriter, r *http.Request, who ctxDaemon) {
		if r.PathValue("daemonID") != who.daemonID {
			writeErr(w, errForbidden("daemon id does not match the device token"))
			return
		}
		next(w, r, who)
	}
}
