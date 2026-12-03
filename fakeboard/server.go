// Package fakeboard is a faithful, single-process, in-memory ARP v1 server
// (docs/protocol-spec/README.md) for tests and for local manual runs through
// cmd/fakeboard.
//
// Design notes:
//   - All state sits behind one mutex. That trivially provides the per-agent
//     critical section of the claim (README §6.3) and makes every state
//     transition a compare-and-set on the current status (README §5).
//   - Every timing decision uses Options.Now, so tests drive time with a fake
//     clock and call Sweep explicitly. Only the wake keepalive uses a real
//     ticker (see Options.WakeKeepalive).
//   - Device and run tokens are authenticated through their SHA-256 only
//     (README §4.1, §7). As a test affordance the plaintext run token of the
//     current assignment is also kept in RunState.RunToken.
//   - Events are stored as received (after NUL stripping): server-side
//     redaction (README §8) is out of scope for this fake.
//   - Server-assigned ids are random UUIDs.
//   - Claims are built under the single mutex and cannot fail per item, so
//     the fake never produces a partial batch (README §6.3).
package fakeboard

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
)

// Options configures a Server. The zero value is usable.
type Options struct {
	// Now is the clock used for every timing decision. Default time.Now.
	Now func() time.Time
	// Config is served in register; WithDefaults is applied.
	Config arp.Config
	// Capabilities are the server_capabilities. Default: arp.v1, wake.sse,
	// wake.websocket.
	Capabilities []string
	// Logger is optional.
	Logger *slog.Logger

	// WakeKeepalive overrides Config.Wake.KeepaliveS for the real-time
	// keepalive ticker of the wake channel, so that tests do not wait whole
	// seconds. Zero means Config.Wake.KeepaliveS.
	WakeKeepalive time.Duration
	// RuntimeConcurrency is the maximum number of active (dispatched or
	// running) runs per runtime. Zero means unlimited.
	RuntimeConcurrency int
	// OnQueued, if set, is called synchronously every time a run becomes
	// queued (enqueue, deferred promotion, retry, redelivery), before the
	// owning daemon is woken (README §9.3). It must not call back into the
	// Server while holding its own locks that the Server could wait on.
	OnQueued func(RunState)
}

// AgentSpec describes an agent bound to the runtime (DaemonID, Provider).
type AgentSpec struct {
	DaemonID    string
	Provider    string
	Concurrency int // default 1
	Model       *string
	Effort      *string

	// Optional extras copied into every RunAssignment.
	Brief      string
	CustomArgs []string
	Env        map[string]string
	MCPServers []arp.MCPServer
	Skills     []arp.Skill
	Policy     *arp.Policy
}

// RunSpec describes a run to enqueue.
type RunSpec struct {
	AgentID     string
	Subject     arp.Subject
	Prompt      string
	Priority    int       // higher is claimed first
	FireAt      time.Time // in the future → deferred
	Workspace   *arp.Workspace
	MaxAttempts int // default 2

	// Limits overrides the default limits (idle 7200 s, first progress 120 s).
	Limits *arp.Limits
}

// RunState is a snapshot of a run.
type RunState struct {
	ID, AgentID, RuntimeID, DispatchToken, ParentRunID, SessionID, Branch, Output, Message string

	Attempt         int
	Status          arp.RunStatus
	CancelRequested bool
	SessionPoisoned bool
	FailureReason   arp.FailureReason
	RunToken        string

	// Additions.
	Subject          arp.Subject
	Prompt           string
	Priority         int
	Workspace        arp.Workspace
	Resume           *arp.Resume
	CleanupConfirmed bool
	Stats            *arp.Stats
}

// RuntimeState is a snapshot of a runtime.
type RuntimeState struct {
	ID, DaemonID, Provider, Version string
	Status                          arp.RuntimeStatus
	UnavailableReason               *string
	LastSeen                        time.Time
	Fresh                           bool // available, heartbeating and not deregistered
}

// Server is the in-memory ARP v1 server.
type Server struct {
	now       func() time.Time
	cfg       arp.Config
	caps      []string
	log       *slog.Logger
	keepalive time.Duration
	rtLimit   int
	onQueued  func(RunState)

	mu           sync.Mutex
	deviceTokens map[string]*deviceToken // by sha256
	pairCodes    map[string]*pairCode
	daemons      map[string]*daemon
	runtimes     map[string]*runtime
	agents       map[string]*agent
	runs         map[string]*run
	runOrder     []*run
	runTokens    map[string]*runToken     // by sha256
	commands     map[string][]arp.Command // pending, level-triggered (README §6.2)
	owners       map[string]string        // daemon_id → user (README §4.1)
	wakeSubs     map[string]map[*wakeSub]struct{}
	faults       map[string]*fault
	seq          int64
	closed       chan struct{}
	closeOnce    sync.Once
}

type deviceToken struct {
	user      string
	daemonID  string
	expiresAt time.Time
	revoked   bool
}

type pairCode struct {
	user      string
	expiresAt time.Time
	challenge string // empty: verifier not checked
}

type daemon struct {
	id           string
	deviceName   string
	registered   bool
	capabilities []string
	client       string
}

type runtime struct {
	id, daemonID, provider, version string
	status                          arp.RuntimeStatus
	unavailableReason               *string
	lastSeen                        time.Time
	deregistered                    bool
}

type agent struct {
	id        string
	spec      AgentSpec
	runtimeID string
}

type run struct {
	RunState
	createdSeq   int64
	fireAt       time.Time
	maxAttempts  int
	limits       arp.Limits
	dispatchedAt time.Time
	lastContact  time.Time // dispatch or lease renewal
	leaseExp     time.Time // prepare lease; zero until the first renewal
	// tokenRevoked is set when the server fails the run (sweeper,
	// recover-orphans, forgotten run): non-terminal calls with the dispatch
	// token get 409 stale_dispatch, terminal calls 200 already_terminal
	// (README §6.4).
	tokenRevoked bool
	// missedBeats counts consecutive heartbeats, received after start, that
	// did not list this running run in active_run_ids (README §6.2).
	missedBeats  int
	cancelAt     time.Time
	finishedAt   time.Time
	runTokenHash string
	runTokenExp  time.Time
	events       map[int64]arp.Event
	usage        []arp.Usage
}

type runToken struct {
	runID     string
	expiresAt time.Time
}

// New returns a Server.
func New(opts Options) *Server {
	s := &Server{
		now:          opts.Now,
		cfg:          opts.Config.WithDefaults(),
		caps:         slices.Clone(opts.Capabilities),
		log:          opts.Logger,
		keepalive:    opts.WakeKeepalive,
		rtLimit:      opts.RuntimeConcurrency,
		onQueued:     opts.OnQueued,
		deviceTokens: map[string]*deviceToken{},
		pairCodes:    map[string]*pairCode{},
		daemons:      map[string]*daemon{},
		runtimes:     map[string]*runtime{},
		agents:       map[string]*agent{},
		runs:         map[string]*run{},
		runTokens:    map[string]*runToken{},
		commands:     map[string][]arp.Command{},
		owners:       map[string]string{},
		wakeSubs:     map[string]map[*wakeSub]struct{}{},
		faults:       map[string]*fault{},
		closed:       make(chan struct{}),
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.caps == nil {
		s.caps = []string{arp.CapV1, arp.CapWakeSSE, arp.CapWakeWebSocket}
	}
	if s.log == nil {
		s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.keepalive <= 0 {
		s.keepalive = time.Duration(s.cfg.Wake.KeepaliveS) * time.Second
	}
	return s
}

// Config returns the effective protocol configuration.
func (s *Server) Config() arp.Config { return s.cfg }

// Close ends every open wake stream. The Server keeps answering HTTP calls.
func (s *Server) Close() { s.closeOnce.Do(func() { close(s.closed) }) }

// ---- tokens and ids ----

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func newSecret(prefix string) string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

func hashToken(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

const deviceTokenTTL = 90 * 24 * time.Hour

// DefaultUser owns the devices and pairing codes created without an explicit
// user.
const DefaultUser = "user"

// AddDevice pre-pairs daemonID for DefaultUser (skipping the browser login)
// and returns a new device token for it.
func (s *Server) AddDevice(daemonID string) (deviceToken string) {
	return s.AddDeviceForUser(DefaultUser, daemonID)
}

// AddDeviceForUser pre-pairs daemonID for user. It panics if daemonID
// already belongs to another user (README §4.1).
func (s *Server) AddDeviceForUser(user, daemonID string) (deviceToken string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner, ok := s.owners[daemonID]; ok && owner != user {
		panic("fakeboard: daemon " + daemonID + " belongs to another user")
	}
	return s.issueDeviceTokenLocked(user, daemonID)
}

func (s *Server) issueDeviceTokenLocked(user, daemonID string) string {
	s.owners[daemonID] = user
	tok := newSecret(arp.DeviceTokenPrefix)
	s.deviceTokens[hashToken(tok)] = &deviceToken{user: user, daemonID: daemonID, expiresAt: s.now().Add(deviceTokenTTL)}
	return tok
}

// SetDeviceTokenExpiry changes the expiry of a device token (to test renewal
// and token_expired). It reports whether the token exists.
func (s *Server) SetDeviceTokenExpiry(token string, at time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	dt, ok := s.deviceTokens[hashToken(token)]
	if ok {
		dt.expiresAt = at
	}
	return ok
}

// RevokeDevice revokes every device token of daemonID.
func (s *Server) RevokeDevice(daemonID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, dt := range s.deviceTokens {
		if dt.daemonID == daemonID {
			dt.revoked = true
		}
	}
}

const pairCodeTTL = 120 * time.Second

// NewPairingCode returns a one-time code of DefaultUser valid for 120 s
// (README §4.1) for POST /pair/exchange. The PKCE verifier is only checked
// for length: use NewPairingCodeS256 to also verify it against a challenge.
func (s *Server) NewPairingCode() (code string) { return s.NewPairingCodeFor(DefaultUser, "") }

// NewPairingCodeS256 is NewPairingCode bound to a PKCE S256 code_challenge
// (base64url without padding of SHA-256(code_verifier)). An empty challenge
// disables the check.
func (s *Server) NewPairingCodeS256(challenge string) (code string) {
	return s.NewPairingCodeFor(DefaultUser, challenge)
}

// NewPairingCodeFor is NewPairingCodeS256 for the user who confirmed the
// device in the browser. Exchanging it for a daemon_id that belongs to
// another user fails with 403 forbidden.
func (s *Server) NewPairingCodeFor(user, challenge string) (code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	code = newSecret("pc_")
	s.pairCodes[code] = &pairCode{user: user, expiresAt: s.now().Add(pairCodeTTL), challenge: challenge}
	return code
}

// ---- agents and runs ----

// CreateAgent creates an agent bound to the runtime (spec.DaemonID,
// spec.Provider). The runtime record is created if needed, so that its id is
// stable before the daemon registers.
func (s *Server) CreateAgent(spec AgentSpec) (agentID string) {
	if spec.Concurrency <= 0 {
		spec.Concurrency = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rt := s.runtimeForLocked(spec.DaemonID, spec.Provider)
	a := &agent{id: newID(), spec: spec, runtimeID: rt.id}
	s.agents[a.id] = a
	return a.id
}

// BindAgent rebinds an agent to the runtime (daemonID, provider). Runs already
// queued keep the runtime copied at enqueue and are no longer claimable
// (README §6.3: "agent still bound to that runtime").
func (s *Server) BindAgent(agentID, daemonID, provider string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.agents[agentID]
	if !ok {
		panic("fakeboard: unknown agent " + agentID)
	}
	a.spec.DaemonID, a.spec.Provider = daemonID, provider
	a.runtimeID = s.runtimeForLocked(daemonID, provider).id
}

func (s *Server) runtimeForLocked(daemonID, provider string) *runtime {
	for _, rt := range s.runtimes {
		if rt.daemonID == daemonID && rt.provider == provider {
			return rt
		}
	}
	rt := &runtime{id: newID(), daemonID: daemonID, provider: provider, status: arp.RuntimeUnavailable}
	s.runtimes[rt.id] = rt
	return rt
}

// Enqueue creates a run. A run with FireAt in the future is deferred;
// otherwise it is queued, OnQueued is called and the owning daemon is woken
// with run.available (README §9.3).
func (s *Server) Enqueue(spec RunSpec) (runID string) {
	s.mu.Lock()
	a, ok := s.agents[spec.AgentID]
	if !ok {
		s.mu.Unlock()
		panic("fakeboard: unknown agent " + spec.AgentID)
	}
	if spec.MaxAttempts <= 0 {
		spec.MaxAttempts = 2
	}
	r := s.newRunLocked(a, spec)
	var n notifier
	now := s.now()
	if !r.fireAt.IsZero() && r.fireAt.After(now) {
		r.Status = arp.StatusDeferred
	} else {
		r.Status = arp.StatusQueued
		n.queued(s, r)
	}
	s.mu.Unlock()
	n.flush(s)
	return r.ID
}

func (s *Server) newRunLocked(a *agent, spec RunSpec) *run {
	s.seq++
	ws := defaultWorkspace(a, spec)
	limits := arp.Limits{IdleTimeoutS: 7200, FirstProgressTimeoutS: 120}
	if spec.Limits != nil {
		limits = *spec.Limits
	}
	r := &run{
		RunState: RunState{
			ID:        newID(),
			AgentID:   a.id,
			RuntimeID: a.runtimeID,
			Attempt:   1,
			Subject:   spec.Subject,
			Prompt:    spec.Prompt,
			Priority:  spec.Priority,
			Workspace: ws,
			Resume:    &arp.Resume{},
		},
		createdSeq:  s.seq,
		fireAt:      spec.FireAt,
		maxAttempts: spec.MaxAttempts,
		limits:      limits,
		events:      map[int64]arp.Event{},
	}
	s.runs[r.ID] = r
	s.runOrder = append(s.runOrder, r)
	return r
}

func defaultWorkspace(a *agent, spec RunSpec) arp.Workspace {
	if spec.Workspace != nil {
		ws := *spec.Workspace
		ws.Repos = slices.Clone(ws.Repos)
		return ws
	}
	name := spec.Subject.ID
	if spec.Subject.Key != nil && *spec.Subject.Key != "" {
		name = *spec.Subject.Key
	}
	return arp.Workspace{
		Mode:        arp.ModeLocalWorktree,
		Repos:       []arp.Repo{{Key: "main", URL: "https://example.com/main.git"}},
		PrimaryRepo: "main",
		Branch:      arp.Branch{Name: "agent/" + a.spec.Provider + "/" + name},
	}
}

// RequestCancel cancels a run (README §5, §6.4): queued, deferred and
// dispatched runs become cancelled at once; a running run gets the
// cancel_requested flag and stays running until cancel-ack or the
// cancel_ack_timeout_s sweeper. Terminal runs are left alone.
func (s *Server) RequestCancel(runID string) {
	s.mu.Lock()
	r, ok := s.runs[runID]
	if !ok {
		s.mu.Unlock()
		return
	}
	var n notifier
	switch r.Status {
	case arp.StatusQueued, arp.StatusDeferred, arp.StatusDispatched:
		s.finishLocked(r, arp.StatusCancelled, &n)
	case arp.StatusRunning:
		if !r.CancelRequested {
			r.CancelRequested = true
			r.cancelAt = s.now()
		}
	}
	s.mu.Unlock()
	n.flush(s)
}

func (r *run) snapshot() RunState {
	st := r.RunState
	st.Workspace.Repos = slices.Clone(st.Workspace.Repos)
	if st.Resume != nil {
		res := *st.Resume
		st.Resume = &res
	}
	if st.Stats != nil {
		stats := *st.Stats
		st.Stats = &stats
	}
	return st
}

// Run returns a snapshot of a run.
func (s *Server) Run(runID string) (RunState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[runID]
	if !ok {
		return RunState{}, false
	}
	return r.snapshot(), true
}

// Runs returns every run (retries included) in creation order.
func (s *Server) Runs() []RunState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]RunState, 0, len(s.runOrder))
	for _, r := range s.runOrder {
		out = append(out, r.snapshot())
	}
	return out
}

// Events returns the stored events of a run, ordered by seq.
func (s *Server) Events(runID string) []arp.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[runID]
	if !ok {
		return nil
	}
	return r.sortedEvents()
}

func (r *run) sortedEvents() []arp.Event {
	out := make([]arp.Event, 0, len(r.events))
	for _, e := range r.events {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

// Usage returns the usage snapshots of a run, one per (provider, model).
func (s *Server) Usage(runID string) []arp.Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[runID]
	if !ok {
		return nil
	}
	return slices.Clone(r.usage)
}

// Runtimes returns the runtimes of daemonID.
func (s *Server) Runtimes(daemonID string) []RuntimeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out []RuntimeState
	for _, rt := range s.runtimes {
		if rt.daemonID != daemonID {
			continue
		}
		out = append(out, RuntimeState{
			ID: rt.id, DaemonID: rt.daemonID, Provider: rt.provider, Version: rt.version,
			Status: rt.status, UnavailableReason: rt.unavailableReason, LastSeen: rt.lastSeen,
			Fresh: s.freshLocked(rt, now),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}

// QueueCommand makes cmd pending for daemonID. Commands are level-triggered
// (README §6.2): a pending command is repeated in every heartbeat response
// until its condition clears:
//   - refresh_runtimes: until the next register;
//   - update_available: until the ARP-Client header reports cmd.Version, or
//     WithdrawCommand;
//   - any other type: until WithdrawCommand.
//
// stop_run is derived from active_run_ids at every heartbeat and does not
// need to be queued. Queueing a command equal to a pending one is a no-op.
func (s *Server) QueueCommand(daemonID string, cmd arp.Command) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.commands[daemonID], cmd) {
		s.commands[daemonID] = append(s.commands[daemonID], cmd)
	}
}

// WithdrawCommand removes a pending command equal to cmd (for example an
// update the server no longer offers).
func (s *Server) WithdrawCommand(daemonID string, cmd arp.Command) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropCommandsLocked(daemonID, func(c arp.Command) bool { return c == cmd })
}

func (s *Server) dropCommandsLocked(daemonID string, drop func(arp.Command) bool) {
	cmds := slices.DeleteFunc(s.commands[daemonID], drop)
	if len(cmds) == 0 {
		delete(s.commands, daemonID)
		return
	}
	s.commands[daemonID] = cmds
}

// clearSatisfiedCommandsLocked drops the update_available commands whose
// version the daemon now reports in ARP-Client (lesson 28: an empty version
// never matches).
func (s *Server) clearSatisfiedCommandsLocked(daemonID, clientHeader string) {
	v := clientVersion(clientHeader)
	if v == "" {
		return
	}
	s.dropCommandsLocked(daemonID, func(c arp.Command) bool {
		return c.Type == arp.CmdUpdateAvailable && c.Version == v
	})
}

// clientVersion extracts the version from "name/version (os; arch)".
func clientVersion(h string) string {
	f := strings.Fields(h)
	if len(f) == 0 {
		return ""
	}
	_, v, ok := strings.Cut(f[0], "/")
	if !ok {
		return ""
	}
	return v
}

// StartSweeper runs Sweep every interval until ctx is done.
func (s *Server) StartSweeper(ctx context.Context, every time.Duration) {
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Sweep()
			}
		}
	}()
}

// ---- fault injection ----

type fault struct {
	status int
	code   arp.ErrorCode
	n      int

	// raw faults imitate an intermediary (proxy, load balancer): the body
	// is written as is, without a problem document.
	raw         bool
	contentType string
	body        string
}

// FailNext makes the next n requests matching method and path (built with
// the arp path helpers) fail with status and a problem document carrying
// code, before any other processing. Pass the code that README §3 pairs with
// status (e.g. 409 with arp.CodeStaleDispatch); for 5xx and 408, which have
// no code in §3, pass "". 429 responses carry "Retry-After: 1". Useful to
// test client retries and the outbox.
func (s *Server) FailNext(method, path string, status int, code arp.ErrorCode, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults[method+" "+path] = &fault{status: status, code: code, n: n}
}

// FailNextRaw makes the next n requests matching method and path fail with
// status, contentType and body written verbatim, as an intermediary in front
// of the server would answer (for example a bare 404 or 401 from a proxy).
// README §3: such answers carry no problem document and are transient for
// the daemon.
func (s *Server) FailNextRaw(method, path string, status int, contentType, body string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults[method+" "+path] = &fault{status: status, n: n, raw: true, contentType: contentType, body: body}
}

func (s *Server) takeFault(r *http.Request) (*fault, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.faults[r.Method+" "+r.URL.EscapedPath()]
	if !ok || f.n <= 0 {
		return nil, false
	}
	f.n--
	return f, true
}

// ---- state helpers (all called with s.mu held) ----

func (s *Server) freshLocked(rt *runtime, now time.Time) bool {
	return s.aliveLocked(rt, now) && rt.status == arp.RuntimeAvailable
}

// aliveLocked reports whether the runtime heartbeats (README §11:
// runtime_stale_after_s), regardless of its reported availability.
func (s *Server) aliveLocked(rt *runtime, now time.Time) bool {
	if rt.deregistered || rt.lastSeen.IsZero() {
		return false
	}
	return now.Sub(rt.lastSeen) <= time.Duration(s.cfg.RuntimeStaleAfterS)*time.Second
}

func active(st arp.RunStatus) bool {
	return st == arp.StatusDispatched || st == arp.StatusRunning
}

// finishLocked moves r to a terminal status and kills its run token
// (README §7: valid only while the run is not terminal). When an active run
// ends, the daemon is woken for queued work that the transition unblocked
// (README §9.3).
func (s *Server) finishLocked(r *run, st arp.RunStatus, n *notifier) {
	wasActive := active(r.Status)
	r.Status = st
	r.finishedAt = s.now()
	s.dropRunTokenLocked(r)
	s.log.Debug("run terminal", "run", r.ID, "status", st, "reason", r.FailureReason)
	if wasActive {
		if rt := s.runtimes[r.RuntimeID]; rt != nil {
			s.wakeUnblockedLocked(rt.daemonID, n)
		}
	}
}

// wakeUnblockedLocked sends run.available, once per runtime, for every
// queued run of daemonID that a claim could take now.
func (s *Server) wakeUnblockedLocked(daemonID string, n *notifier) {
	now := s.now()
	if s.countActiveLocked(func(o *run) bool { return s.daemonOfLocked(o) == daemonID }) >= s.cfg.MaxConcurrentRuns {
		return
	}
	for _, q := range s.runOrder {
		if q.Status == arp.StatusQueued && s.daemonOfLocked(q) == daemonID && s.claimableLocked(q, now) {
			n.wakeRuntime(daemonID, q.RuntimeID)
		}
	}
}

func (s *Server) daemonOfLocked(r *run) string {
	if rt := s.runtimes[r.RuntimeID]; rt != nil {
		return rt.daemonID
	}
	return ""
}

func (s *Server) countActiveLocked(match func(*run) bool) int {
	c := 0
	for _, r := range s.runOrder {
		if active(r.Status) && match(r) {
			c++
		}
	}
	return c
}

// claimableLocked reports whether the queued run r passes every per-run
// condition of the claim (README §6.3): agent still bound to the runtime,
// runtime fresh, agent and runtime concurrency, no other active run for the
// same agent and subject. The per-daemon limit is checked by the callers.
func (s *Server) claimableLocked(r *run, now time.Time) bool {
	a := s.agents[r.AgentID]
	rt := s.runtimes[r.RuntimeID]
	switch {
	case a == nil || rt == nil:
		return false
	case a.runtimeID != r.RuntimeID:
		return false
	case !s.freshLocked(rt, now):
		return false
	case s.countActiveLocked(func(o *run) bool { return o.AgentID == a.id }) >= a.spec.Concurrency:
		return false
	case s.rtLimit > 0 && s.countActiveLocked(func(o *run) bool { return o.RuntimeID == rt.id }) >= s.rtLimit:
		return false
	case s.countActiveLocked(func(o *run) bool {
		return o.AgentID == a.id && o.Subject.Type == r.Subject.Type && o.Subject.ID == r.Subject.ID
	}) > 0:
		return false
	}
	return true
}

func (s *Server) dropRunTokenLocked(r *run) {
	if r.runTokenHash != "" {
		delete(s.runTokens, r.runTokenHash)
		r.runTokenHash = ""
	}
}

// notifier collects queued notifications and wake messages during a critical
// section, so that they are delivered after the lock is released.
type notifier struct {
	queuedRuns []RunState
	wakes      []pendingWake
}

type pendingWake struct {
	daemonID string
	msg      arp.WakeMessage
}

func (n *notifier) queued(s *Server, r *run) {
	n.queuedRuns = append(n.queuedRuns, r.snapshot())
	if rt, ok := s.runtimes[r.RuntimeID]; ok {
		n.wakeRuntime(rt.daemonID, rt.id)
	}
}

// wakeRuntime adds run.available{runtimeID} for daemonID, at most once per
// runtime in a critical section.
func (n *notifier) wakeRuntime(daemonID, runtimeID string) {
	data, _ := json.Marshal(arp.RunAvailableData{RuntimeID: runtimeID})
	w := pendingWake{daemonID, arp.WakeMessage{Event: arp.WakeRunAvailable, Data: data}}
	for _, o := range n.wakes {
		if o.daemonID == w.daemonID && o.msg.Event == w.msg.Event && string(o.msg.Data) == string(w.msg.Data) {
			return
		}
	}
	n.wakes = append(n.wakes, w)
}

// flush publishes "queued" first and only then wakes daemons (README §9.3).
func (n *notifier) flush(s *Server) {
	if s.onQueued != nil {
		for _, st := range n.queuedRuns {
			s.onQueued(st)
		}
	}
	for _, w := range n.wakes {
		s.Wake(w.daemonID, w.msg)
	}
}
