package client

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
)

const (
	runA = "01934f6e-0000-7000-8000-00000000000a"
	runB = "01934f6e-0000-7000-8000-00000000000b"
	runC = "01934f6e-0000-7000-8000-00000000000c"
)

func openTestOutbox(t *testing.T) *Outbox {
	t.Helper()
	ob, err := OpenOutbox(filepath.Join(t.TempDir(), "outbox"))
	if err != nil {
		t.Fatal(err)
	}
	return ob
}

func completeReq() arp.CompleteRequest {
	return arp.CompleteRequest{DispatchToken: "dt-1", Output: "done"}
}

func TestOutboxFileIsPrivateAndAtomic(t *testing.T) {
	ob := openTestOutbox(t)
	if err := ob.Put(CompleteReport(runA, completeReq())); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(ob.Dir(), runA+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("report mode %v, want 0600", fi.Mode().Perm())
	}
	di, _ := os.Stat(ob.Dir())
	if di.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v, want 0700", di.Mode().Perm())
	}
	entries, _ := os.ReadDir(ob.Dir())
	if len(entries) != 1 {
		t.Errorf("leftover files: %v", entries)
	}
	r, err := ob.Get(runA)
	if err != nil || r.Kind != ReportComplete || r.Complete.Output != "done" || r.Complete.DispatchToken != "dt-1" {
		t.Fatalf("round trip: %+v %v", r, err)
	}
	b, _ := os.ReadFile(filepath.Join(ob.Dir(), runA+".json"))
	if strings.Contains(string(b), arp.DeviceTokenPrefix) || strings.Contains(string(b), arp.RunTokenPrefix) {
		t.Errorf("token in outbox file: %s", b)
	}
	if _, err := ob.Get(runB); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing report: %v", err)
	}
}

func TestOutboxRejectsUnsafeRunIDs(t *testing.T) {
	ob := openTestOutbox(t)
	for _, id := range []string{"../x", "a/b", "", ".hidden", "..", "a..b"} {
		if err := ob.Put(CompleteReport(id, completeReq())); err == nil {
			t.Errorf("accepted run id %q", id)
		}
	}
	if err := ob.Put(Report{RunID: runA, Kind: ReportFail, Complete: &arp.CompleteRequest{}}); err == nil {
		t.Error("accepted mismatched kind")
	}
}

// Lesson 22: the outbox is scoped to server + profile + daemon.
func TestOutboxDirScopeLesson22(t *testing.T) {
	base := OutboxDir("/r", "https://a.example", "work", "d1")
	for _, other := range []string{
		OutboxDir("/r", "https://b.example", "work", "d1"),
		OutboxDir("/r", "https://a.example", "home", "d1"),
		OutboxDir("/r", "https://a.example", "work", "d2"),
	} {
		if other == base {
			t.Errorf("scopes collide: %s", base)
		}
	}
	if OutboxDir("/r", "https://a.example/", "work", "d1") != base {
		t.Error("trailing slash changes the scope")
	}
	if !strings.HasPrefix(base, "/r/work-") {
		t.Errorf("unexpected dir %s", base)
	}
}

// outcomeServer answers terminal endpoints from a per-run script.
type outcomeServer struct {
	*recorder
	mu     sync.Mutex
	script map[string][]func(http.ResponseWriter)
}

func newOutcomeServer(t *testing.T) *outcomeServer {
	s := &outcomeServer{script: map[string][]func(http.ResponseWriter){}}
	s.recorder = newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(r.URL.Path, "/")
		key := r.URL.Path
		if len(parts) >= 6 && parts[4] == "runs" {
			key = parts[5]
		}
		s.mu.Lock()
		if _, ok := s.script[r.URL.Path]; ok {
			key = r.URL.Path // a script for the exact path wins
		}
		steps := s.script[key]
		var step func(http.ResponseWriter)
		if len(steps) > 0 {
			step = steps[0]
			if len(steps) > 1 {
				s.script[key] = steps[1:]
			}
		}
		s.mu.Unlock()
		if step == nil {
			writeJSON(w, 200, arp.TerminalState{Status: arp.StatusCompleted})
			return
		}
		step(w)
	})
	return s
}

func (s *outcomeServer) on(key string, steps ...func(http.ResponseWriter)) {
	s.mu.Lock()
	s.script[key] = steps
	s.mu.Unlock()
}

func ok200(w http.ResponseWriter) { writeJSON(w, 200, arp.TerminalState{Status: arp.StatusCompleted}) }
func already(w http.ResponseWriter) {
	writeJSON(w, 200, arp.TerminalState{Status: arp.StatusFailed, AlreadyTerminal: true})
}
func alreadyCompleted(w http.ResponseWriter) {
	writeJSON(w, 200, arp.TerminalState{Status: arp.StatusCompleted, AlreadyTerminal: true})
}

// bare404 is a 404 that is not an ARP answer (e.g. a proxy page).
func bare404(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte("<h1>404 Not Found</h1>"))
}
func status(code int, c arp.ErrorCode) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { writeProblem(w, code, c) }
}

func TestDeliverOutcomes(t *testing.T) {
	cases := []struct {
		name     string
		steps    []func(http.ResponseWriter)
		want     Outcome
		keepFile bool
		calls    int
	}{
		{"delivered", []func(http.ResponseWriter){ok200}, OutcomeDelivered, false, 1},
		{"already terminal with the same status is delivered", []func(http.ResponseWriter){alreadyCompleted}, OutcomeDelivered, false, 1},
		{"already terminal with another status is superseded", []func(http.ResponseWriter){already}, OutcomeSuperseded, false, 1},
		{"bare 404 is transient", []func(http.ResponseWriter){bare404}, OutcomePending, true, 6},
		{"404 not_found is a rejection", []func(http.ResponseWriter){status(404, arp.CodeNotFound)}, OutcomePending, true, 1},
		{"stale is dropped silently", []func(http.ResponseWriter){status(409, arp.CodeStaleDispatch)}, OutcomeStale, false, 1},
		{"transient then ok", []func(http.ResponseWriter){status(503, ""), status(500, ""), ok200}, OutcomeDelivered, false, 3},
		// Lesson 22: a success that cannot be delivered stays on disk.
		{"always failing stays pending", []func(http.ResponseWriter){status(502, "")}, OutcomePending, true, 6},
		{"unauthorized stays pending", []func(http.ResponseWriter){status(401, arp.CodeTokenExpired)}, OutcomePending, true, 1},
		{"permanent rejection stays pending", []func(http.ResponseWriter){status(409, arp.CodeInvalidTransition)}, OutcomePending, true, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newOutcomeServer(t)
			srv.on(runA, tc.steps...)
			ar := &afterRecorder{}
			c := newTestClient(t, srv.URL, func(o *Options) { o.After = ar.After })
			ob := openTestOutbox(t)
			d, err := c.Deliver(context.Background(), ob, CompleteReport(runA, completeReq()))
			if err != nil {
				t.Fatal(err)
			}
			if d.Outcome != tc.want {
				t.Errorf("outcome %v, want %v (err %v)", d.Outcome, tc.want, d.Err)
			}
			if n := len(srv.Requests()); n != tc.calls {
				t.Errorf("%d calls, want %d", n, tc.calls)
			}
			_, gerr := ob.Get(runA)
			if exists := gerr == nil; exists != tc.keepFile {
				t.Errorf("file exists=%v, want %v", exists, tc.keepFile)
			}
		})
	}
}

func TestDeliverBackoffSchedule(t *testing.T) {
	srv := newOutcomeServer(t)
	srv.on(runA, status(500, ""))
	ar := &afterRecorder{}
	c := newTestClient(t, srv.URL, func(o *Options) { o.After = ar.After })
	if _, err := c.Deliver(context.Background(), openTestOutbox(t), CompleteReport(runA, completeReq())); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, 64 * time.Second}
	if got := ar.Delays(); !equalDurations(got, want) {
		t.Errorf("schedule %v, want %v", got, want)
	}
}

func TestDeliverTruncatesFailMessage(t *testing.T) {
	srv := newOutcomeServer(t)
	c := newTestClient(t, srv.URL, nil)
	msg := strings.Repeat("é", 3000) // 6000 bytes
	if _, err := c.Deliver(context.Background(), openTestOutbox(t), FailReport(runA, arp.FailRequest{DispatchToken: "d", FailureReason: arp.FailAgentError, Message: msg})); err != nil {
		t.Fatal(err)
	}
	var body arp.FailRequest
	_ = json.Unmarshal(srv.Requests()[0].Body, &body)
	if len(body.Message) > arp.MaxFailMessage || !strings.HasPrefix(msg, body.Message) || len(body.Message) < arp.MaxFailMessage-1 {
		t.Errorf("message length %d", len(body.Message))
	}
}

// quarantineSetup stores a complete for runA whose /complete is always
// rejected with 400, and replays it until it is quarantined (the 4th
// replay: 3 rejections over at least 10 minutes).
func quarantineSetup(t *testing.T, failSteps ...func(http.ResponseWriter)) (*outcomeServer, *Client, *Outbox, ReplayResult) {
	t.Helper()
	srv := newOutcomeServer(t)
	srv.on(arp.PathComplete(runA), func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", arp.ProblemContentType)
		w.WriteHeader(400)
		_ = json.NewEncoder(w).Encode(arp.Problem{Title: "bad", Status: 400, Code: arp.CodeInvalidRequest, Detail: "output too long"})
	})
	if len(failSteps) > 0 {
		srv.on(arp.PathFail(runA), failSteps...)
	}
	clock := newFakeClock()
	c := newTestClient(t, srv.URL, func(o *Options) { o.Now = clock.Now })
	ob := openTestOutbox(t)
	sess, branch := "sess-1", "agent/x"
	req := completeReq()
	req.SessionID, req.Branch = &sess, &branch
	if err := ob.Put(CompleteReport(runA, req)); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		res, _ := c.ReplayOutbox(ctx, ob)
		if len(res.Pending) != 1 || len(res.Quarantined) != 0 {
			t.Fatalf("replay %d: %+v", i, res)
		}
		clock.Advance(4 * time.Minute)
	}
	// Three rejections but only 8 minutes apart: still pending, no fail yet.
	if r, _ := ob.Get(runA); len(r.Rejections) != 3 || r.Kind != ReportComplete {
		t.Fatalf("rejections %d kind %s", len(r.Rejections), r.Kind)
	}
	res, _ := c.ReplayOutbox(ctx, ob)
	if len(res.Quarantined) != 1 {
		t.Fatalf("not quarantined: %+v", res)
	}
	if q, _ := ob.Quarantined(); len(q) != 1 || q[0] != runA {
		t.Errorf("quarantined %v", q)
	}
	orig, err := ob.GetQuarantined(runA, ReportComplete)
	if err != nil || orig.Complete == nil || orig.Complete.Output != "done" {
		t.Errorf("original not kept for diagnosis: %+v %v", orig, err)
	}
	return srv, c, ob, res
}

// README §11: a quarantined complete is replaced by a synthetic fail.
func TestQuarantinedCompleteSendsSyntheticFail(t *testing.T) {
	srv, _, ob, res := quarantineSetup(t)
	if len(res.Pending) != 0 {
		t.Errorf("synthetic fail delivered, yet pending: %+v", res)
	}
	if p, _ := ob.Pending(); len(p) != 0 {
		t.Errorf("still pending: %v", p)
	}
	reqs := srv.Requests()
	last := reqs[len(reqs)-1]
	if last.Path != arp.PathFail(runA) {
		t.Fatalf("last request %s", last.Path)
	}
	var f arp.FailRequest
	if err := json.Unmarshal(last.Body, &f); err != nil {
		t.Fatal(err)
	}
	if f.FailureReason != arp.FailAgentError || f.DispatchToken != "dt-1" || f.SessionPoisoned ||
		f.SessionID == nil || *f.SessionID != "sess-1" || f.Branch == nil || *f.Branch != "agent/x" {
		t.Errorf("synthetic fail %+v", f)
	}
	for _, want := range []string{"400", "invalid_request", "output too long"} {
		if !strings.Contains(f.Message, want) {
			t.Errorf("message %q lacks %q", f.Message, want)
		}
	}
	if !strings.Contains(string(last.Body), `"session_poisoned":false`) {
		t.Errorf("session_poisoned not sent: %s", last.Body)
	}
}

// The synthetic fail is durable: a transient failure keeps it in the
// outbox, and the run is listed in pending_terminal_run_ids.
func TestSyntheticFailPendingIsReplayedAndProtected(t *testing.T) {
	srv, c, ob, res := quarantineSetup(t, status(503, ""), ok200)
	if strings.Join(res.Pending, ",") != runA {
		t.Errorf("pending %+v", res)
	}
	r, err := ob.Get(runA)
	if err != nil || r.Kind != ReportFail || !r.Synthetic {
		t.Fatalf("synthetic fail not stored: %+v %v", r, err)
	}
	srv.on(arp.PathRecoverOrphans(testDaemonID), func(w http.ResponseWriter) { writeJSON(w, 200, map[string]any{}) })
	// Recover: the replay delivers the fail now; then nothing is pending.
	rr, err := c.Recover(context.Background(), ob)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rr.Replay.Delivered, ",") != runA || len(rr.PendingTerminalRunIDs) != 0 {
		t.Errorf("recover %+v", rr)
	}
}

func TestSyntheticFailPendingInRecoverOrphans(t *testing.T) {
	srv, c, ob, _ := quarantineSetup(t, status(503, ""))
	srv.on(arp.PathRecoverOrphans(testDaemonID), func(w http.ResponseWriter) { writeJSON(w, 200, map[string]any{}) })
	rr, err := c.Recover(context.Background(), ob)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rr.PendingTerminalRunIDs, ",") != runA {
		t.Errorf("pending_terminal_run_ids %v", rr.PendingTerminalRunIDs)
	}
	reqs := srv.Requests()
	var body arp.RecoverOrphansRequest
	_ = json.Unmarshal(reqs[len(reqs)-1].Body, &body)
	if strings.Join(body.PendingTerminalRunIDs, ",") != runA {
		t.Errorf("sent %v", body.PendingTerminalRunIDs)
	}
}

func TestSyntheticFailStaleIsDropped(t *testing.T) {
	_, _, ob, res := quarantineSetup(t, status(409, arp.CodeStaleDispatch))
	if len(res.Pending) != 0 {
		t.Errorf("pending %+v", res)
	}
	if p, _ := ob.Pending(); len(p) != 0 {
		t.Errorf("stale synthetic fail kept: %v", p)
	}
	if q, _ := ob.Quarantined(); len(q) != 1 {
		t.Errorf("original lost: %v", q)
	}
}

// Transient failures alone never turn a success into a failure (lesson 22).
func TestTransientNeverBecomesFailLesson22(t *testing.T) {
	srv := newOutcomeServer(t)
	srv.on(runA, status(503, ""))
	clock := newFakeClock()
	c := newTestClient(t, srv.URL, func(o *Options) { o.Now = clock.Now })
	ob := openTestOutbox(t)
	_ = ob.Put(CompleteReport(runA, completeReq()))
	for i := 0; i < 6; i++ {
		_, _ = c.ReplayOutbox(context.Background(), ob)
		clock.Advance(10 * time.Minute)
	}
	for _, p := range srv.Paths() {
		if strings.HasSuffix(p, "/fail") {
			t.Fatalf("success converted to failure: %s", p)
		}
	}
	if r, err := ob.Get(runA); err != nil || r.Kind != ReportComplete || len(r.Rejections) != 0 {
		t.Errorf("report %+v %v", r, err)
	}
}

func TestReplayOutboxMixed(t *testing.T) {
	srv := newOutcomeServer(t)
	srv.on(runA, alreadyCompleted)
	srv.on(runB, status(409, arp.CodeStaleDispatch))
	srv.on(runC, status(503, ""))
	c := newTestClient(t, srv.URL, nil)
	ob := openTestOutbox(t)
	_ = ob.Put(CompleteReport(runA, completeReq()))
	_ = ob.Put(FailReport(runB, arp.FailRequest{DispatchToken: "d", FailureReason: arp.FailAgentError}))
	_ = ob.Put(CancelAckReport(runC, arp.CancelAckRequest{DispatchToken: "d", CleanupConfirmed: true}))
	res, err := c.ReplayOutbox(context.Background(), ob)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Delivered, ",") != runA || strings.Join(res.Stale, ",") != runB || strings.Join(res.Pending, ",") != runC {
		t.Errorf("result %+v", res)
	}
	want := []string{"POST " + arp.PathComplete(runA), "POST " + arp.PathFail(runB), "POST " + arp.PathCancelAck(runC)}
	if got := srv.Paths(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("paths %v", got)
	}
	if p, _ := ob.Pending(); len(p) != 1 || p[0] != runC {
		t.Errorf("pending %v", p)
	}
}

// README §6.1 and lesson 24: outbox replay first, then recover-orphans with
// the still pending ids, only once per process.
func TestRecoverOrderAndOnceLesson24(t *testing.T) {
	srv := newOutcomeServer(t)
	srv.on(runA, ok200)
	srv.on(runB, status(503, ""))
	srv.on(arp.PathRecoverOrphans(testDaemonID), func(w http.ResponseWriter) {
		writeJSON(w, 200, arp.RecoverOrphansResponse{RecoveredRunIDs: []string{runC}})
	})
	c := newTestClient(t, srv.URL, nil)
	ob := openTestOutbox(t)
	_ = ob.Put(CompleteReport(runA, completeReq()))
	_ = ob.Put(CompleteReport(runB, completeReq()))

	res, err := c.Recover(context.Background(), ob)
	if err != nil {
		t.Fatal(err)
	}
	paths := srv.Paths()
	want := []string{"POST " + arp.PathComplete(runA), "POST " + arp.PathComplete(runB), "POST " + arp.PathRecoverOrphans(testDaemonID)}
	if strings.Join(paths, "|") != strings.Join(want, "|") {
		t.Fatalf("order %v", paths)
	}
	var body arp.RecoverOrphansRequest
	_ = json.Unmarshal(srv.Requests()[2].Body, &body)
	if strings.Join(body.PendingTerminalRunIDs, ",") != runB {
		t.Errorf("pending_terminal_run_ids %v", body.PendingTerminalRunIDs)
	}
	if strings.Join(res.RecoveredRunIDs, ",") != runC {
		t.Errorf("recovered %v", res.RecoveredRunIDs)
	}

	// A later re-registration must not call recover-orphans again.
	if _, err := c.Recover(context.Background(), ob); !errors.Is(err, ErrAlreadyRecovered) {
		t.Fatalf("second Recover: %v", err)
	}
	if _, err := c.RecoverOrphans(context.Background(), arp.RecoverOrphansRequest{}); !errors.Is(err, ErrAlreadyRecovered) {
		t.Fatalf("RecoverOrphans after Recover: %v", err)
	}
	if n := len(srv.Requests()); n != 3 {
		t.Errorf("second Recover made requests: %d", n)
	}
}

func TestRecoverRetriableAfterFailure(t *testing.T) {
	srv := newOutcomeServer(t)
	srv.on(arp.PathRecoverOrphans(testDaemonID), status(503, ""), func(w http.ResponseWriter) {
		writeJSON(w, 200, map[string]any{})
	})
	c := newTestClient(t, srv.URL, nil)
	ob := openTestOutbox(t)
	if _, err := c.Recover(context.Background(), ob); !IsRetryable(err) {
		t.Fatalf("want transient error, got %v", err)
	}
	if _, err := c.Recover(context.Background(), ob); err != nil {
		t.Fatalf("retry: %v", err)
	}
	var body map[string]any
	_ = json.Unmarshal(srv.Requests()[1].Body, &body)
	if ids, ok := body["pending_terminal_run_ids"].([]any); !ok || len(ids) != 0 {
		t.Errorf("pending_terminal_run_ids must be [] not null: %v", body)
	}
}

// Lesson 23: a cancellation can arrive between the agent's exit and
// complete; CompleteRun checks status first.
func TestCompleteRunFinalStatusLesson23(t *testing.T) {
	t.Run("cancel requested", func(t *testing.T) {
		srv := newOutcomeServer(t)
		srv.on(runA, func(w http.ResponseWriter) {
			writeJSON(w, 200, arp.StatusResponse{Status: arp.StatusRunning, CancelRequested: true})
		})
		c := newTestClient(t, srv.URL, nil)
		ob := openTestOutbox(t)
		_, err := c.CompleteRun(context.Background(), ob, runA, completeReq())
		if !errors.Is(err, ErrCancelRequested) {
			t.Fatalf("got %v", err)
		}
		if p := srv.Paths(); len(p) != 1 || p[0] != "GET "+arp.PathStatus(runA) {
			t.Errorf("paths %v", p)
		}
		if ids, _ := ob.Pending(); len(ids) != 0 {
			t.Errorf("complete stored despite cancel: %v", ids)
		}
	})
	t.Run("running", func(t *testing.T) {
		srv := newOutcomeServer(t)
		srv.on(runA, func(w http.ResponseWriter) {
			writeJSON(w, 200, arp.StatusResponse{Status: arp.StatusRunning})
		}, ok200)
		c := newTestClient(t, srv.URL, nil)
		d, err := c.CompleteRun(context.Background(), openTestOutbox(t), runA, completeReq())
		if err != nil || d.Outcome != OutcomeDelivered {
			t.Fatalf("%v %v", d, err)
		}
	})
	t.Run("status unreachable does not lose the success", func(t *testing.T) {
		srv := newOutcomeServer(t)
		srv.on(runA, status(503, ""), ok200)
		c := newTestClient(t, srv.URL, nil)
		d, err := c.CompleteRun(context.Background(), openTestOutbox(t), runA, completeReq())
		if err != nil || d.Outcome != OutcomeDelivered {
			t.Fatalf("%v %v", d, err)
		}
	})
	t.Run("not found", func(t *testing.T) {
		srv := newOutcomeServer(t)
		srv.on(runA, status(404, arp.CodeNotFound))
		c := newTestClient(t, srv.URL, nil)
		if _, err := c.CompleteRun(context.Background(), openTestOutbox(t), runA, completeReq()); !IsNotFound(err) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("bare 404 on the check does not lose the success", func(t *testing.T) {
		srv := newOutcomeServer(t)
		srv.on(runA, bare404, ok200)
		c := newTestClient(t, srv.URL, nil)
		d, err := c.CompleteRun(context.Background(), openTestOutbox(t), runA, completeReq())
		if err != nil || d.Outcome != OutcomeDelivered {
			t.Fatalf("%v %v", d, err)
		}
	})
	for _, st := range []arp.RunStatus{arp.StatusCompleted, arp.StatusFailed, arp.StatusCancelled} {
		t.Run("already "+string(st), func(t *testing.T) {
			srv := newOutcomeServer(t)
			srv.on(runA, func(w http.ResponseWriter) {
				writeJSON(w, 200, arp.StatusResponse{Status: st, CancelRequested: st == arp.StatusCancelled})
			})
			c := newTestClient(t, srv.URL, nil)
			ob := openTestOutbox(t)
			_, err := c.CompleteRun(context.Background(), ob, runA, completeReq())
			var te *RunTerminalError
			if !errors.Is(err, ErrRunTerminal) || errors.Is(err, ErrCancelRequested) || !errors.As(err, &te) || te.Status != st {
				t.Fatalf("got %v", err)
			}
			if len(srv.Requests()) != 1 {
				t.Errorf("paths %v", srv.Paths())
			}
			if ids, _ := ob.Pending(); len(ids) != 0 {
				t.Errorf("stored %v", ids)
			}
		})
	}
}

func TestRunOutboxRetriesUntilEmpty(t *testing.T) {
	srv := newOutcomeServer(t)
	srv.on(runA, status(503, ""), status(503, ""), ok200)
	ar := &afterRecorder{}
	c := newTestClient(t, srv.URL, func(o *Options) { o.After = ar.After; o.ReplayMaxBackoff = 5 * time.Second })
	ob := openTestOutbox(t)
	_ = ob.Put(CompleteReport(runA, completeReq()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	trigger := make(chan struct{})
	go func() { done <- c.RunOutbox(ctx, ob, trigger) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if p, _ := ob.Pending(); len(p) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("outbox never drained")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("RunOutbox returned %v", err)
	}
	if d := ar.Delays(); len(d) < 2 || d[0] != 4*time.Second || d[1] != 5*time.Second {
		t.Errorf("replay backoff %v", d)
	}
}

// A 200 already_terminal whose status is not the one the report sets is a
// distinct outcome: the report is dropped (nothing more can be done) and the
// caller learns the server's status.
func TestDeliverSuperseded(t *testing.T) {
	cases := []struct {
		name   string
		report Report
		server arp.RunStatus
		want   Outcome
	}{
		{"complete vs failed", CompleteReport(runA, completeReq()), arp.StatusFailed, OutcomeSuperseded},
		{"complete vs cancelled", CompleteReport(runA, completeReq()), arp.StatusCancelled, OutcomeSuperseded},
		{"fail vs completed", FailReport(runA, arp.FailRequest{DispatchToken: "d", FailureReason: arp.FailAgentError}), arp.StatusCompleted, OutcomeSuperseded},
		{"fail vs failed", FailReport(runA, arp.FailRequest{DispatchToken: "d", FailureReason: arp.FailAgentError}), arp.StatusFailed, OutcomeDelivered},
		{"cancel-ack vs cancelled", CancelAckReport(runA, arp.CancelAckRequest{DispatchToken: "d"}), arp.StatusCancelled, OutcomeDelivered},
		{"cancel-ack vs completed", CancelAckReport(runA, arp.CancelAckRequest{DispatchToken: "d"}), arp.StatusCompleted, OutcomeSuperseded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newOutcomeServer(t)
			srv.on(runA, func(w http.ResponseWriter) {
				writeJSON(w, 200, arp.TerminalState{Status: tc.server, AlreadyTerminal: true})
			})
			c := newTestClient(t, srv.URL, nil)
			ob := openTestOutbox(t)
			d, err := c.Deliver(context.Background(), ob, tc.report)
			if err != nil || d.Outcome != tc.want || d.State.Status != tc.server {
				t.Fatalf("delivery %+v %v, want %v", d, err, tc.want)
			}
			if p, _ := ob.Pending(); len(p) != 0 {
				t.Errorf("report kept: %v", p)
			}
		})
	}

	// Replay reports it separately.
	srv := newOutcomeServer(t)
	srv.on(runA, already)
	c := newTestClient(t, srv.URL, nil)
	ob := openTestOutbox(t)
	_ = ob.Put(CompleteReport(runA, completeReq()))
	res, err := c.ReplayOutbox(context.Background(), ob)
	if err != nil || strings.Join(res.Superseded, ",") != runA || len(res.Delivered) != 0 {
		t.Fatalf("replay %+v %v", res, err)
	}
	if p, _ := ob.Pending(); len(p) != 0 {
		t.Errorf("report kept: %v", p)
	}
}

// A bare 404 (not an ARP answer) never counts toward quarantine, however
// long it lasts; a 404 not_found does.
func TestBare404NeverQuarantines(t *testing.T) {
	srv := newOutcomeServer(t)
	srv.on(runA, bare404)
	clock := newFakeClock()
	c := newTestClient(t, srv.URL, func(o *Options) { o.Now = clock.Now; o.OutboxRetry = Backoff{Attempts: 1} })
	ob := openTestOutbox(t)
	_ = ob.Put(CompleteReport(runA, completeReq()))
	for i := 0; i < 6; i++ {
		res, err := c.ReplayOutbox(context.Background(), ob)
		if err != nil || strings.Join(res.Pending, ",") != runA {
			t.Fatalf("replay %d: %+v %v", i, res, err)
		}
		clock.Advance(10 * time.Minute)
	}
	if r, err := ob.Get(runA); err != nil || len(r.Rejections) != 0 {
		t.Fatalf("report %+v %v", r, err)
	}
	if q, _ := ob.Quarantined(); len(q) != 0 {
		t.Fatalf("quarantined %v", q)
	}
}

func writeTemp(t *testing.T, dir, runID, suffix string, data []byte, mod time.Time) string {
	t.Helper()
	p := filepath.Join(dir, tmpPrefix+runID+reportExt+"-"+suffix)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if !mod.IsZero() {
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func reportJSON(t *testing.T, r Report) []byte {
	t.Helper()
	r.Version = reportVersion
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A crash after the fsync of the temp file but before its rename leaves the
// only copy of the report there: OpenOutbox adopts it.
func TestOutboxAdoptsValidTemp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "outbox")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := CompleteReport(runA, arp.CompleteRequest{DispatchToken: "dt", Output: "old"})
	newer := CompleteReport(runA, arp.CompleteRequest{DispatchToken: "dt", Output: "new"})
	p1 := writeTemp(t, dir, runA, "1", reportJSON(t, old), now.Add(-time.Minute))
	p2 := writeTemp(t, dir, runA, "2", reportJSON(t, newer), now)
	ob, err := OpenOutbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ob.Get(runA)
	if err != nil || r.Complete.Output != "new" {
		t.Fatalf("adopted %+v %v", r, err)
	}
	for _, p := range []string{p1, p2} {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("temp %s left behind", p)
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, runA+reportExt)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("adopted file %v %v", fi, err)
	}
	if ids, _ := ob.Pending(); strings.Join(ids, ",") != runA {
		t.Errorf("pending %v", ids)
	}
}

// A valid temp next to an existing report file: the report file was the
// last commit, the temp is removed.
func TestOutboxTempWithFinalIsDeleted(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "outbox")
	ob, err := OpenOutbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := ob.Put(CompleteReport(runA, completeReq())); err != nil {
		t.Fatal(err)
	}
	p := writeTemp(t, dir, runA, "9", reportJSON(t, CompleteReport(runA, arp.CompleteRequest{DispatchToken: "dt", Output: "temp"})), time.Time{})
	ob2, err := OpenOutbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("temp not removed")
	}
	if r, err := ob2.Get(runA); err != nil || r.Complete.Output != "done" {
		t.Errorf("report %+v %v", r, err)
	}
	if c, _ := ob2.Corrupt(); len(c) != 0 {
		t.Errorf("corrupt %v", c)
	}
}

// A crash between temp write and rename may leave a torn temp file: it is
// moved to corrupt/ for diagnosis, never deleted, and the previous report
// stays intact.
func TestOutboxCrashLeftovers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "outbox")
	ob, err := OpenOutbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := ob.Put(CompleteReport(runA, completeReq())); err != nil {
		t.Fatal(err)
	}
	torn := writeTemp(t, dir, runA, "123", []byte(`{"version":1,"run_id":"`), time.Time{})
	// Valid JSON but a report of another run than the file name says.
	other := writeTemp(t, dir, runB, "7", reportJSON(t, CompleteReport(runC, completeReq())), time.Time{})
	empty := writeTemp(t, dir, runC, "8", nil, time.Time{})
	ob2, err := OpenOutbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{torn, other, empty} {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("temp %s still in the outbox", p)
		}
		moved := filepath.Join(dir, corruptDir, strings.TrimPrefix(filepath.Base(p), "."))
		if _, err := os.Stat(moved); err != nil {
			t.Errorf("not kept for diagnosis: %v", err)
		}
	}
	if c, _ := ob2.Corrupt(); len(c) != 3 {
		t.Errorf("corrupt %v", c)
	}
	ids, _ := ob2.Pending()
	if len(ids) != 1 || ids[0] != runA {
		t.Errorf("pending %v", ids)
	}
	if r, err := ob2.Get(runA); err != nil || r.Complete.Output != "done" {
		t.Errorf("report damaged: %v", err)
	}
	// Opening again is a no-op.
	if _, err := OpenOutbox(dir); err != nil {
		t.Fatal(err)
	}
	if c, _ := ob2.Corrupt(); len(c) != 3 {
		t.Errorf("corrupt after reopen %v", c)
	}
}
