package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
)

// ReportKind is the terminal endpoint a Report targets.
type ReportKind string

const (
	ReportComplete  ReportKind = "complete"
	ReportFail      ReportKind = "fail"
	ReportCancelAck ReportKind = "cancel_ack"
)

// targetStatus is the run status the report sets when accepted.
func (k ReportKind) targetStatus() arp.RunStatus {
	switch k {
	case ReportComplete:
		return arp.StatusCompleted
	case ReportFail:
		return arp.StatusFailed
	case ReportCancelAck:
		return arp.StatusCancelled
	}
	return ""
}

// Quarantine policy (README §11): a report is moved aside only after this
// many permanent rejections spread over at least QuarantineSpan.
const (
	QuarantineRejections = 3
	QuarantineSpan       = 10 * time.Minute
)

const reportVersion = 1

// Report is a terminal outcome as stored in the outbox. Exactly one of
// Complete, Fail and CancelAck is set, matching Kind.
//
// The file holds the dispatch token, which is a fencing value needed to
// deliver the report, not a credential. Device and run tokens are never
// stored (README §11).
type Report struct {
	Version   int                   `json:"version"`
	RunID     string                `json:"run_id"`
	Kind      ReportKind            `json:"kind"`
	Complete  *arp.CompleteRequest  `json:"complete,omitempty"`
	Fail      *arp.FailRequest      `json:"fail,omitempty"`
	CancelAck *arp.CancelAckRequest `json:"cancel_ack,omitempty"`
	CreatedAt arp.Time              `json:"created_at"`
	// Synthetic marks a fail generated for a quarantined complete.
	Synthetic bool `json:"synthetic,omitempty"`
	// Rejections records the time of each permanent 4xx rejection.
	Rejections []arp.Time `json:"rejections,omitempty"`
}

// CompleteReport builds a complete report.
func CompleteReport(runID string, req arp.CompleteRequest) Report {
	return Report{RunID: runID, Kind: ReportComplete, Complete: &req}
}

// FailReport builds a fail report; Message is cut to arp.MaxFailMessage.
func FailReport(runID string, req arp.FailRequest) Report {
	req.Message = truncateUTF8(req.Message, arp.MaxFailMessage)
	return Report{RunID: runID, Kind: ReportFail, Fail: &req}
}

// CancelAckReport builds a cancel-ack report.
func CancelAckReport(runID string, req arp.CancelAckRequest) Report {
	return Report{RunID: runID, Kind: ReportCancelAck, CancelAck: &req}
}

func (r Report) validate() error {
	if err := validRunID(r.RunID); err != nil {
		return err
	}
	n := 0
	for _, set := range []bool{r.Complete != nil, r.Fail != nil, r.CancelAck != nil} {
		if set {
			n++
		}
	}
	ok := n == 1 && ((r.Kind == ReportComplete && r.Complete != nil) ||
		(r.Kind == ReportFail && r.Fail != nil) ||
		(r.Kind == ReportCancelAck && r.CancelAck != nil))
	if !ok {
		return fmt.Errorf("arp outbox: report %s: kind %q does not match its body", r.RunID, r.Kind)
	}
	return nil
}

var runIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// validRunID rejects ids that could escape the outbox directory: the id comes
// from the server and becomes a file name.
func validRunID(id string) error {
	if !runIDRe.MatchString(id) || strings.Contains(id, "..") {
		return fmt.Errorf("arp outbox: unsafe run id %q", id)
	}
	return nil
}

// OutboxDir returns the outbox directory for one (server, profile, daemon)
// scope under root. Reports of different servers, profiles or daemons never
// mix (lesson 22).
func OutboxDir(root, serverURL, profile, daemonID string) string {
	sum := sha256.Sum256([]byte(strings.TrimRight(serverURL, "/") + "\x00" + profile + "\x00" + daemonID))
	return filepath.Join(root, safeName(profile)+"-"+hex.EncodeToString(sum[:8]))
}

func safeName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
	if len(s) > 32 {
		s = s[:32]
	}
	if s == "" {
		s = "default"
	}
	return s
}

// Outbox is the durable store of terminal reports (README §11): one file
// per run, mode 0600, written to a temporary file, fsynced, atomically
// renamed, then the directory is fsynced. A report survives a crash at any
// point: either the old file, the new file or no file (never a torn one) is
// visible.
//
// An Outbox is safe for concurrent use; operations on the same run are
// serialized.
type Outbox struct {
	dir string

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

const (
	reportExt     = ".json"
	tmpPrefix     = ".tmp-"
	quarantineDir = "quarantine"
	quarantineSep = "~"
	corruptDir    = "corrupt"
)

// OpenOutbox opens (creating it with mode 0700) the outbox directory and
// recovers the temporary files left by a crash. A crash after the fsync of
// the temporary file but before its rename leaves the only copy of a report
// there, so a temporary file is never silently deleted:
//   - it holds a valid report and the run has no report file: it is adopted
//     (atomically renamed into place);
//   - it holds a valid report but the run already has a report file: the
//     report file is the last one that was committed, the temporary one is
//     deleted;
//   - it does not parse as a report of the run named in the file name: it
//     is moved to the corrupt/ subdirectory for diagnosis (see Corrupt).
//
// When several valid temporary files exist for a run without a report file,
// the most recently modified one is adopted.
func OpenOutbox(dir string) (*Outbox, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("arp outbox: %w", err)
	}
	if err := recoverTemps(dir); err != nil {
		return nil, err
	}
	return &Outbox{dir: dir, locks: map[string]*sync.Mutex{}}, nil
}

type tempFile struct {
	name  string
	runID string
	mod   time.Time
	valid bool
}

// recoverTemps applies the rules of OpenOutbox to dir.
func recoverTemps(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("arp outbox: %w", err)
	}
	var temps []tempFile
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), tmpPrefix) {
			continue
		}
		tf := tempFile{name: e.Name()}
		if fi, err := e.Info(); err == nil {
			tf.mod = fi.ModTime()
		}
		tf.runID, tf.valid = parseTemp(dir, e.Name())
		temps = append(temps, tf)
	}
	// Newest first, so the newest valid temp of a run is the one adopted.
	sort.SliceStable(temps, func(i, j int) bool { return temps[i].mod.After(temps[j].mod) })
	changed := false
	for _, tf := range temps {
		p := filepath.Join(dir, tf.name)
		if !tf.valid {
			if err := moveToCorrupt(dir, tf.name); err != nil {
				return err
			}
			changed = true
			continue
		}
		final := filepath.Join(dir, tf.runID+reportExt)
		if _, err := os.Lstat(final); err == nil {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("arp outbox: %w", err)
			}
		} else if errors.Is(err, fs.ErrNotExist) {
			if err := os.Rename(p, final); err != nil {
				return fmt.Errorf("arp outbox: adopt %s: %w", tf.name, err)
			}
		} else {
			return fmt.Errorf("arp outbox: %w", err)
		}
		changed = true
	}
	if changed {
		return syncDir(dir)
	}
	return nil
}

// parseTemp reports the run id encoded in a temp file name
// (.tmp-<run>.json-<random>) and whether the file holds a valid report of
// that run.
func parseTemp(dir, name string) (string, bool) {
	rest := strings.TrimPrefix(name, tmpPrefix)
	i := strings.LastIndex(rest, reportExt+"-")
	if i <= 0 {
		return "", false
	}
	id := rest[:i]
	if validRunID(id) != nil {
		return "", false
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return id, false
	}
	var r Report
	if err := json.Unmarshal(b, &r); err != nil || r.validate() != nil || r.RunID != id {
		return id, false
	}
	return id, true
}

// moveToCorrupt moves dir/name to dir/corrupt/, keeping it for diagnosis.
func moveToCorrupt(dir, name string) error {
	cd := filepath.Join(dir, corruptDir)
	if err := os.MkdirAll(cd, 0o700); err != nil {
		return fmt.Errorf("arp outbox: %w", err)
	}
	// Drop the leading dot so the file is visible to whoever inspects it.
	dst := filepath.Join(cd, strings.TrimPrefix(name, "."))
	if err := os.Rename(filepath.Join(dir, name), dst); err != nil {
		return fmt.Errorf("arp outbox: move %s to %s: %w", name, corruptDir, err)
	}
	return syncDir(cd)
}

// Corrupt returns the sorted names of the files moved to the corrupt/
// subdirectory (unreadable temporary files found by OpenOutbox).
func (o *Outbox) Corrupt() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(o.dir, corruptDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("arp outbox: %w", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}

// Dir returns the outbox directory.
func (o *Outbox) Dir() string { return o.dir }

func (o *Outbox) runLock(runID string) *sync.Mutex {
	o.mu.Lock()
	defer o.mu.Unlock()
	l, ok := o.locks[runID]
	if !ok {
		l = &sync.Mutex{}
		o.locks[runID] = l
	}
	return l
}

func (o *Outbox) path(runID string) string { return filepath.Join(o.dir, runID+reportExt) }

// Put durably stores r, replacing any previous report for the same run.
func (o *Outbox) Put(r Report) error {
	if err := r.validate(); err != nil {
		return err
	}
	l := o.runLock(r.RunID)
	l.Lock()
	defer l.Unlock()
	return o.put(r)
}

func (o *Outbox) put(r Report) error {
	r.Version = reportVersion
	if r.CreatedAt.IsZero() {
		r.CreatedAt = arp.NewTime(time.Now())
	}
	b, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("arp outbox: encode %s: %w", r.RunID, err)
	}
	return writeFileAtomic(o.dir, r.RunID+reportExt, b)
}

// writeFileAtomic writes dir/name via temp file + fsync + rename + dir fsync.
func writeFileAtomic(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, tmpPrefix+name+"-*")
	if err != nil {
		return fmt.Errorf("arp outbox: %w", err)
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("arp outbox: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("arp outbox: write %s: %w", name, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("arp outbox: fsync %s: %w", name, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("arp outbox: close %s: %w", name, err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return fmt.Errorf("arp outbox: rename %s: %w", name, err)
	}
	ok = true
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("arp outbox: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("arp outbox: fsync dir: %w", err)
	}
	return nil
}

// Get loads the report of runID. It returns an error satisfying
// errors.Is(err, fs.ErrNotExist) when there is none.
func (o *Outbox) Get(runID string) (Report, error) {
	if err := validRunID(runID); err != nil {
		return Report{}, err
	}
	return o.load(runID)
}

func (o *Outbox) load(runID string) (Report, error) {
	var r Report
	b, err := os.ReadFile(o.path(runID))
	if err != nil {
		return r, fmt.Errorf("arp outbox: %w", err)
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, fmt.Errorf("arp outbox: decode %s: %w", runID, err)
	}
	return r, nil
}

// Remove deletes the report of runID (no error if absent).
func (o *Outbox) Remove(runID string) error {
	if err := validRunID(runID); err != nil {
		return err
	}
	l := o.runLock(runID)
	l.Lock()
	defer l.Unlock()
	return o.remove(runID)
}

func (o *Outbox) remove(runID string) error {
	if err := os.Remove(o.path(runID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("arp outbox: %w", err)
	}
	return syncDir(o.dir)
}

// Pending returns the sorted run ids that still have a report to deliver.
// This is the pending_terminal_run_ids list of recover-orphans.
func (o *Outbox) Pending() ([]string, error) { return listReports(o.dir) }

// Quarantined returns the sorted run ids with a report in quarantine.
func (o *Outbox) Quarantined() ([]string, error) {
	names, err := listReports(filepath.Join(o.dir, quarantineDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var ids []string
	for _, n := range names {
		id, _, _ := strings.Cut(n, quarantineSep)
		if len(ids) == 0 || ids[len(ids)-1] != id {
			ids = append(ids, id)
		}
	}
	return ids, err
}

// GetQuarantined loads the quarantined report of runID for the given kind.
func (o *Outbox) GetQuarantined(runID string, kind ReportKind) (Report, error) {
	var r Report
	if err := validRunID(runID); err != nil {
		return r, err
	}
	b, err := os.ReadFile(filepath.Join(o.dir, quarantineDir, runID+quarantineSep+string(kind)+reportExt))
	if err != nil {
		return r, fmt.Errorf("arp outbox: %w", err)
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, fmt.Errorf("arp outbox: decode quarantined %s: %w", runID, err)
	}
	return r, nil
}

func listReports(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("arp outbox: %w", err)
	}
	var ids []string
	for _, e := range entries {
		n := e.Name()
		if e.Type().IsRegular() && strings.HasSuffix(n, reportExt) && !strings.HasPrefix(n, ".") {
			ids = append(ids, strings.TrimSuffix(n, reportExt))
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// quarantine moves the report of runID to quarantine/<run>~<kind>.json, so a
// quarantined complete and a later quarantined synthetic fail do not
// overwrite each other.
func (o *Outbox) quarantine(runID string, kind ReportKind) error {
	qd := filepath.Join(o.dir, quarantineDir)
	if err := os.MkdirAll(qd, 0o700); err != nil {
		return fmt.Errorf("arp outbox: %w", err)
	}
	name := runID + quarantineSep + string(kind) + reportExt
	if err := os.Rename(o.path(runID), filepath.Join(qd, name)); err != nil {
		return fmt.Errorf("arp outbox: quarantine %s: %w", runID, err)
	}
	if err := syncDir(qd); err != nil {
		return err
	}
	return syncDir(o.dir)
}

// ---- delivery ----

// Outcome is what happened to a report after a delivery attempt.
type Outcome int

const (
	// OutcomeDelivered: 2xx, including an already_terminal answer whose
	// status is the one the report sets; file removed.
	OutcomeDelivered Outcome = iota + 1
	// OutcomeStale: 409 stale_dispatch; the assignment was lost, the file is
	// removed silently.
	OutcomeStale
	// OutcomePending: transient failure, 401/403 or permanent rejection
	// below the quarantine threshold; the file stays for replay.
	OutcomePending
	// OutcomeQuarantined: permanently rejected QuarantineRejections times
	// over QuarantineSpan; moved to the quarantine directory and kept for
	// diagnosis. A quarantined complete is replaced in the outbox by a
	// synthetic fail (see Delivery.SyntheticFail).
	OutcomeQuarantined
	// OutcomeBusy: another goroutine is delivering this run right now.
	OutcomeBusy
	// OutcomeSuperseded: 200 already_terminal with a status different from
	// the one the report sets (e.g. a complete answered with failed: the
	// server closed the run otherwise in the meantime). Nothing more can be
	// done: the file is removed, a warning is logged and Delivery.State
	// carries the server's status.
	OutcomeSuperseded
)

func (o Outcome) String() string {
	switch o {
	case OutcomeDelivered:
		return "delivered"
	case OutcomeStale:
		return "stale"
	case OutcomePending:
		return "pending"
	case OutcomeQuarantined:
		return "quarantined"
	case OutcomeBusy:
		return "busy"
	case OutcomeSuperseded:
		return "superseded"
	}
	return "unknown"
}

// Delivery is the result of Deliver.
type Delivery struct {
	Outcome Outcome
	// State is the server's answer when Outcome is OutcomeDelivered or
	// OutcomeSuperseded.
	State arp.TerminalState
	// Err is the last error (nil when delivered).
	Err error
	// SyntheticFail is the outcome of the first attempt of the synthetic
	// fail that replaces a quarantined complete (0 if none was created).
	// When it is OutcomePending the fail stays in the outbox, is replayed
	// like any report and is listed by Pending.
	SyntheticFail Outcome
}

// Deliver stores r in the outbox and then sends it, retrying transient
// failures with Options.OutboxRetry (4/8/16/32/64 s). A report that was not
// acknowledged stays on disk for ReplayOutbox: transient failures never
// turn a success into a failure (lesson 22). Only a quarantined complete
// (a permanent rejection, README §11) is replaced by a synthetic fail.
//
// The returned error is non-nil only if the report could not be stored.
func (c *Client) Deliver(ctx context.Context, ob *Outbox, r Report) (Delivery, error) {
	if r.Kind == ReportFail && r.Fail != nil {
		r.Fail.Message = truncateUTF8(r.Fail.Message, arp.MaxFailMessage)
	}
	if err := r.validate(); err != nil {
		return Delivery{}, err
	}
	l := ob.runLock(r.RunID)
	l.Lock()
	defer l.Unlock()
	if r.CreatedAt.IsZero() {
		r.CreatedAt = arp.NewTime(c.now())
	}
	if err := ob.put(r); err != nil {
		return Delivery{}, err
	}
	var d Delivery
	_ = c.Retry(ctx, c.outboxB, func(ctx context.Context) error {
		d = c.attempt(ctx, ob, &r)
		return d.Err
	})
	if d.Outcome == 0 {
		d.Outcome = OutcomePending
	}
	return d, nil
}

// send performs one HTTP call for r.
func (c *Client) send(ctx context.Context, r Report) (arp.TerminalState, error) {
	switch r.Kind {
	case ReportComplete:
		return c.Complete(ctx, r.RunID, *r.Complete)
	case ReportFail:
		return c.Fail(ctx, r.RunID, *r.Fail)
	case ReportCancelAck:
		return c.CancelAck(ctx, r.RunID, *r.CancelAck)
	}
	return arp.TerminalState{}, fmt.Errorf("arp outbox: unknown report kind %q", r.Kind)
}

// attempt sends r once and updates the outbox accordingly. The caller holds
// the run lock.
func (c *Client) attempt(ctx context.Context, ob *Outbox, r *Report) Delivery {
	st, err := c.send(ctx, *r)
	log := c.log.With("run_id", r.RunID, "kind", string(r.Kind))
	switch k := KindOf(err); {
	case err == nil:
		if rerr := ob.remove(r.RunID); rerr != nil {
			log.Warn("outbox: delivered but could not remove report", "err", rerr)
		}
		if want := r.Kind.targetStatus(); st.AlreadyTerminal && st.Status != want {
			log.Warn("outbox: run already terminal with another outcome; report superseded",
				"sent", string(want), "server_status", string(st.Status))
			return Delivery{Outcome: OutcomeSuperseded, State: st}
		}
		return Delivery{Outcome: OutcomeDelivered, State: st}
	case k == KindStaleDispatch:
		// Lost the assignment: discard silently (README §1.3).
		_ = ob.remove(r.RunID)
		return Delivery{Outcome: OutcomeStale}
	case k == KindUnauthorized || k == KindForbidden || IsRetryable(err) || k == KindCanceled || k == KindOther:
		// Credential problems are not a rejection of the report itself.
		return Delivery{Outcome: OutcomePending, Err: err}
	case IsPermanent(err):
		now := c.now()
		r.Rejections = append(r.Rejections, arp.NewTime(now))
		log.Warn("outbox: report rejected", "err", err, "rejections", len(r.Rejections))
		if len(r.Rejections) >= QuarantineRejections && now.Sub(r.Rejections[0].Time) >= QuarantineSpan {
			if qerr := ob.put(*r); qerr == nil {
				if qerr = ob.quarantine(r.RunID, r.Kind); qerr == nil {
					log.Error("outbox: report quarantined", "err", err)
					d := Delivery{Outcome: OutcomeQuarantined, Err: err}
					if r.Kind == ReportComplete {
						d.SyntheticFail = c.syntheticFail(ctx, ob, r, err)
					}
					return d
				}
			}
		}
		if perr := ob.put(*r); perr != nil {
			log.Warn("outbox: could not record rejection", "err", perr)
		}
		return Delivery{Outcome: OutcomePending, Err: err}
	default:
		return Delivery{Outcome: OutcomePending, Err: err}
	}
}

// syntheticFail replaces a quarantined complete with a fail (README §11):
// agent_error, the reason of the last rejection in the message, the
// original session_id and branch, session_poisoned false. It is stored in
// the outbox (durable) and attempted once; replay retries it later. The
// caller holds the run lock.
func (c *Client) syntheticFail(ctx context.Context, ob *Outbox, orig *Report, rejection error) Outcome {
	msg := "complete permanently rejected by the server"
	var e *Error
	if errors.As(rejection, &e) {
		msg += fmt.Sprintf(" (HTTP %d", e.StatusCode)
		if e.Problem != nil {
			msg += " " + string(e.Problem.Code)
			if e.Problem.Detail != "" {
				msg += ": " + e.Problem.Detail
			}
		} else if e.Body != "" {
			msg += ": " + e.Body
		}
		msg += ")"
	}
	msg += fmt.Sprintf("; rejected %d times since %s; original kept in quarantine",
		len(orig.Rejections), orig.Rejections[0].UTC().Format(arp.TimeLayout))
	f := FailReport(orig.RunID, arp.FailRequest{
		DispatchToken:   orig.Complete.DispatchToken,
		FailureReason:   arp.FailAgentError,
		Message:         msg,
		SessionID:       orig.Complete.SessionID,
		Branch:          orig.Complete.Branch,
		SessionPoisoned: false,
	})
	f.Synthetic = true
	f.CreatedAt = arp.NewTime(c.now())
	if err := ob.put(f); err != nil {
		c.log.Error("outbox: could not store synthetic fail", "run_id", orig.RunID, "err", err)
		return OutcomePending
	}
	return c.attempt(ctx, ob, &f).Outcome
}

// ReplayResult lists the run ids by outcome of one ReplayOutbox pass.
// A quarantined complete whose synthetic fail is still pending appears in
// both Quarantined and Pending.
type ReplayResult struct {
	Delivered   []string
	Stale       []string
	Pending     []string
	Quarantined []string
	// Superseded lists runs that the server had already closed with another
	// outcome (OutcomeSuperseded); their reports were removed.
	Superseded []string
}

// ReplayOutbox makes one delivery attempt for every pending report (README
// §11: at startup and after each reconnect). Already-terminal answers count
// as delivered when the status matches and as superseded otherwise (the
// report is dropped either way); stale reports are dropped silently;
// anything else stays.
// Runs being delivered concurrently are reported as pending.
func (c *Client) ReplayOutbox(ctx context.Context, ob *Outbox) (ReplayResult, error) {
	var res ReplayResult
	ids, err := ob.Pending()
	if err != nil {
		return res, err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			res.Pending = append(res.Pending, id)
			continue
		}
		d := c.replayOne(ctx, ob, id)
		switch d.Outcome {
		case OutcomeDelivered:
			res.Delivered = append(res.Delivered, id)
		case OutcomeStale:
			res.Stale = append(res.Stale, id)
		case OutcomeSuperseded:
			res.Superseded = append(res.Superseded, id)
		case OutcomeQuarantined:
			res.Quarantined = append(res.Quarantined, id)
			if d.SyntheticFail == OutcomePending || d.SyntheticFail == OutcomeBusy {
				res.Pending = append(res.Pending, id)
			}
		default:
			res.Pending = append(res.Pending, id)
		}
	}
	return res, nil
}

func (c *Client) replayOne(ctx context.Context, ob *Outbox, id string) Delivery {
	if validRunID(id) != nil {
		return Delivery{Outcome: OutcomePending}
	}
	l := ob.runLock(id)
	if !l.TryLock() {
		return Delivery{Outcome: OutcomeBusy}
	}
	defer l.Unlock()
	r, err := ob.load(id)
	if errors.Is(err, fs.ErrNotExist) {
		return Delivery{Outcome: OutcomeDelivered} // delivered meanwhile
	}
	if err != nil || r.validate() != nil || r.RunID != id {
		c.log.Error("outbox: unreadable report kept for diagnosis", "run_id", id, "err", err)
		return Delivery{Outcome: OutcomePending}
	}
	return c.attempt(ctx, ob, &r)
}

// RunOutbox replays the outbox until ctx ends: immediately, then whenever
// trigger fires (e.g. after the wake channel or the network comes back) and,
// while reports remain, on a backoff growing up to Options.ReplayMaxBackoff.
func (c *Client) RunOutbox(ctx context.Context, ob *Outbox, trigger <-chan struct{}) error {
	b := c.backoff(Backoff{Initial: c.outboxB.Initial, Max: c.replayMax})
	n := 0
	for {
		res, err := c.ReplayOutbox(ctx, ob)
		if err != nil {
			c.log.Warn("outbox: replay failed", "err", err)
		}
		var wait <-chan time.Time
		if err != nil || len(res.Pending) > 0 {
			wait = b.after(b.Delay(n))
			n++
		} else {
			n = 0
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-trigger:
		case <-wait:
		}
	}
}

// ---- startup recovery (README §6.1) ----

// ErrAlreadyRecovered is returned by Recover after it has succeeded once in
// this process: recover-orphans during a live re-registration would kill
// active runs (lesson 24).
var ErrAlreadyRecovered = errors.New("arp client: recover-orphans already done by this client")

// RecoverResult is the outcome of Recover.
type RecoverResult struct {
	Replay                ReplayResult
	PendingTerminalRunIDs []string
	RecoveredRunIDs       []string
}

// RecoverOrphans calls POST /daemons/{id}/recover-orphans directly. It
// shares Recover's once-per-Client guard: after a success (here or in
// Recover) it returns ErrAlreadyRecovered without any request. Prefer
// Recover, which also enforces the outbox-replay-first order.
func (c *Client) RecoverOrphans(ctx context.Context, req arp.RecoverOrphansRequest) (arp.RecoverOrphansResponse, error) {
	c.recoverMu.Lock()
	defer c.recoverMu.Unlock()
	if c.recovered {
		return arp.RecoverOrphansResponse{}, ErrAlreadyRecovered
	}
	out, err := c.recoverOrphans(ctx, req)
	if err == nil {
		c.recovered = true
	}
	return out, err
}

// Recover performs the mandatory post-registration sequence of README §6.1,
// at most once per Client. It is the intended entry point. The guard is per
// Client, not per process: the daemon must keep one Client for its whole
// life, across re-registrations and profile switches (lesson 24).
// Steps:
//  1. replay the outbox, so outcomes saved before a crash arrive first;
//  2. POST recover-orphans with the run ids still in the outbox.
//
// If recover-orphans fails, Recover can be called again. Once it succeeded,
// further calls return ErrAlreadyRecovered without any request. The daemon
// must not claim before Recover succeeds.
func (c *Client) Recover(ctx context.Context, ob *Outbox) (RecoverResult, error) {
	c.recoverMu.Lock()
	defer c.recoverMu.Unlock()
	var res RecoverResult
	if c.recovered {
		return res, ErrAlreadyRecovered
	}
	if ob == nil {
		return res, errors.New("arp client: Recover needs the outbox (README §11)")
	}
	rep, err := c.ReplayOutbox(ctx, ob)
	res.Replay = rep
	if err != nil {
		return res, err
	}
	pending, err := ob.Pending()
	if err != nil {
		return res, err
	}
	res.PendingTerminalRunIDs = pending
	out, err := c.recoverOrphans(ctx, arp.RecoverOrphansRequest{PendingTerminalRunIDs: pending})
	if err != nil {
		return res, err
	}
	res.RecoveredRunIDs = out.RecoveredRunIDs
	c.recovered = true
	return res, nil
}

// ErrCancelRequested is returned by CompleteRun when the final status check
// shows a cancellation: the caller sends cancel-ack instead (lesson 23).
var ErrCancelRequested = errors.New("arp client: cancellation requested before complete")

// CompleteRun performs the final status check required before complete
// (README §6.4, lesson 23) and then delivers the complete report through the
// outbox.
//   - the run is already terminal (completed, failed or cancelled): a
//     *RunTerminalError (errors.Is ErrRunTerminal), nothing is sent and no
//     cancel-ack either: the run is over.
//   - cancel_requested: ErrCancelRequested, nothing is sent; the caller
//     acknowledges the cancellation instead.
//   - 404 not_found: the IsNotFound error; the run is gone.
//   - a transient error on the check (including a bare 404) does not block
//     the success: the complete is stored and delivered anyway.
func (c *Client) CompleteRun(ctx context.Context, ob *Outbox, runID string, req arp.CompleteRequest) (Delivery, error) {
	st, err := c.Status(ctx, runID)
	switch {
	case err == nil:
		switch PollActionOf(st, nil) {
		case PollStop:
			return Delivery{}, &RunTerminalError{RunID: runID, Status: st.Status}
		case PollCancel:
			return Delivery{}, ErrCancelRequested
		}
	case IsNotFound(err), IsStaleDispatch(err), KindOf(err) == KindCanceled:
		return Delivery{}, err
	default:
		c.log.Warn("final status check failed; delivering complete anyway", "run_id", runID, "err", err)
	}
	return c.Deliver(ctx, ob, CompleteReport(runID, req))
}
