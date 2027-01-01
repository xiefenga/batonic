package daemon

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

type controlMerger struct{ writes atomic.Int32 }

func (*controlMerger) VerifyMethod(context.Context, platform.MergeWrite) error { return nil }
func (w *controlMerger) Submit(context.Context, platform.MergeWrite) (platform.MergeReceipt, error) {
	w.writes.Add(1)
	return platform.MergeReceipt{ID: "123", Queued: true}, nil
}

func TestMergeControl(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d, r := reviewFixture(t)
	d.source = queueSource{r.source}
	task, err := d.db.Task(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	task, err = d.db.Transition(ctx, task, "AwaitingMerge", "", "")
	if err != nil {
		t.Fatal(err)
	}
	id := platform.MergeIdentity{Host: d.p.Host, Repository: d.p.Repository, RepositoryID: d.p.RepositoryID, OwnerID: 2, CoderID: d.p.CoderID, ReviewerID: d.p.ReviewerID, MergerID: 88}
	e := workflow.MergeEvidence{TargetSHA: strings.Repeat("a", 40), Identity: id, Change: platform.PullRequest{Number: task.PullRequest, HeadSHA: task.HeadSHA, Target: task.Target, Branch: task.Branch}, AuthorID: id.CoderID, ApproverID: id.ReviewerID, ApprovedHead: task.HeadSHA, ChecksHead: task.HeadSHA, Authorized: true, Managed: true, OpenNonDraft: true, WriterIdle: true, RequiredChecksSatisfied: true, DiscussionsClear: true, ConflictFree: true, RequirementsVerified: true, QueuePolicyKnown: true, ConditionalQueue: true}
	writer := new(controlMerger)
	s := newScheduler(1)
	var revoke atomic.Bool
	c := mergeControls{d.db, d.home, s, func(_ context.Context, _ *store.Store, _ string, _ int64, authorize MergeAuthorization) (MergeService, error) {
		return MergeService{generation: "test", Store: d.db, Identity: id, Writer: writer, Observe: func(ctx context.Context, current store.Task) (workflow.MergeEvidence, error) {
			if revoke.Swap(false) {
				if err := os.WriteFile(filepath.Join(d.home, "config.yaml"), []byte("merge: {mode: manual}"), 0600); err != nil {
					return workflow.MergeEvidence{}, err
				}
			}
			live := e
			live.Method, live.Authorized = authorize(ctx, current)
			return live, nil
		}}, nil
	}}
	endpoint := ipc.Isolated(rand.Uint64())
	server, err := endpoint.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server.SetMerge(d.home, c.preview)
	server.SetAutoMerge(func(ctx context.Context, m ipc.MergeTarget) (ipc.MergeResult, ipc.MergeSubmit) {
		return s.previewAutoMerge(ctx, d.db, d.home, m)
	})
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, cancel, d.db, 1) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	m := ipc.MergeTarget{Project: d.p.ID, Issue: task.Issue, Task: task.ID, Version: task.Version, Change: task.PullRequest, Host: d.p.Host, Repository: d.p.Repository, Target: task.Target, Head: task.HeadSHA, Unique: true}
	call := func(ticket, state string) string {
		t.Helper()
		r, err := endpoint.Merge(ctx, d.home, m, ticket)
		if err != nil || r.State != state {
			t.Fatalf("want %s, got %s %s %v", state, r.State, r.Reason, err)
		}
		if state == "ready" && (!r.Queue || r.Method != "squash" || r.Checks == "") {
			t.Fatal("bad preview")
		}
		return r.Ticket
	}
	mode := func(value string) {
		if err := os.WriteFile(filepath.Join(d.home, "config.yaml"), []byte("merge: {mode: "+value+"}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	call("", "refused")
	mode("confirm")
	cfg, err := config.Load(d.home, d.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.settings = map[int64]projectSettings{d.p.ID: {cfg: cfg, observations: &observationPolicy{expired: make(chan struct{})}}}
	s.mu.Unlock()
	if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	consent := func(action, ticket, want string) string {
		t.Helper()
		a := m
		a.Consent = action
		r, err := endpoint.Merge(ctx, d.home, a, ticket)
		if err != nil || r.State != want {
			t.Fatal(action, want, r, err)
		}
		if want == "ready" && (r.Policy != "confirm" || r.Method != "squash" || r.Decision != action) {
			t.Fatal("incorrect task preview", r)
		}
		return r.Ticket
	}
	consent("on", call("", "ready"), "refused")
	call(consent("on", "", "ready"), "refused")
	grant := consent("on", "", "ready")
	consent("on", grant, "enabled")
	consent("on", grant, "refused")
	consent("off", consent("off", "", "ready"), "disabled")
	choice, rev, err := d.db.AutoMergeConsent(ctx, task)
	if err != nil || rev != 2 || !choice.Off || writer.writes.Load() != 0 {
		t.Fatal("unsafe consent update", choice, rev, err)
	}
	live := c
	live.prepare = NewMergeService
	refusal, submit := live.preview(ctx, m)
	if refusal.State != "refused" || !strings.Contains(refusal.Reason, "Merger") || submit != nil {
		t.Fatal("missing registration did not block preview", refusal)
	}
	if err = d.db.BindMerger(ctx, d.p.ID, id, store.MergerBinding{BotID: id.MergerID, Generation: "test"}, ""); err != nil {
		t.Fatal(err)
	}
	ticket := call("", "ready")
	mode("manual")
	call(ticket, "refused")
	mode("confirm")
	call(ticket, "refused")
	m.Version++
	call("", "refused")
	m.Version--
	ticket = call("", "ready")
	revoke.Store(true)
	call(ticket, "refused")
	call(ticket, "refused")
	mode("confirm")
	ticket = call("", "ready")
	call(ticket, "waiting")
	call(ticket, "refused")
	call(call("", "ready"), "refused")
	rows, err := d.db.WaitingMerges(ctx, d.p.ID, task.Target)
	if err != nil || len(rows) != 1 || rows[0].Automatic || rows[0].TargetSHA != e.TargetSHA || writer.writes.Load() != 0 {
		t.Fatal(rows, err, writer.writes.Load())
	}
	status, err := store.ReadStatus(ctx, d.home, true, task.Issue)
	if err != nil || len(status) != 1 || status[0].MergeState != "waiting" {
		t.Fatal(status, err)
	}
	r.source.baseline = strings.Repeat("b", 40)
	if err = s.pollMerges(ctx, d, []Result{result(task)}, c.prepare); !errors.Is(err, store.ErrStale) || writer.writes.Load() != 0 {
		t.Fatal("stale target evidence", err)
	}
	e.TargetSHA = r.source.baseline
	if err = s.pollMerges(ctx, d, []Result{result(task)}, c.prepare); err != nil {
		t.Fatal(err)
	}
	intent, err := d.db.MergeIntent(ctx, task.ID)
	if err != nil || intent.Automatic || intent.State != "queued" || intent.Version != task.Version+1 {
		t.Fatal(intent, err)
	}
	if writer.writes.Load() != 1 {
		t.Fatal("incorrect dispatch count")
	}
}

type pollReceiptReader struct {
	changedHeadReader
}

func (*pollReceiptReader) ConfirmMerge(context.Context, platform.MergeWrite) (bool, error) {
	return false, nil
}

func TestReconcileMergesAfterRestart(t *testing.T) {
	ctx := t.Context()
	d, _ := reviewFixture(t)
	task, err := d.db.Task(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	task, err = d.db.Transition(ctx, task, "AwaitingMerge", "", "")
	if err != nil {
		t.Fatal(err)
	}
	id := platform.MergeIdentity{Host: d.p.Host, Repository: d.p.Repository, RepositoryID: d.p.RepositoryID, OwnerID: 2, CoderID: d.p.CoderID, ReviewerID: d.p.ReviewerID, MergerID: 88}
	reserved, err := d.db.ReserveMerge(ctx, task, id, true)
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.db.MergeIntent(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.db.ObserveMerge(ctx, m, platform.MergeReceipt{ID: "original"}); err != nil {
		t.Fatal(err)
	}
	if err = d.db.Close(); err != nil {
		t.Fatal(err)
	}
	d.db = openOfflineStore(t, d.home)
	s := newScheduler(1)
	reader := new(pollReceiptReader)
	opens := 0
	open := func(_ context.Context, db *store.Store, home string, project int64, authorize MergeAuthorization) (MergeService, error) {
		if db != d.db || home != d.home || project != d.p.ID || authorize != nil {
			t.Fatal("expected read-only recovery for the original project")
		}
		opens++
		return MergeService{Store: db, Identity: id, reader: reader}, nil
	}
	poll := func(receipt platform.MergeReceipt, want string) {
		t.Helper()
		reader.result = receipt
		if err := s.pollMerges(ctx, d, nil, open); err != nil {
			t.Fatal(err)
		}
		got, err := d.db.MergeIntent(ctx, task.ID)
		if err != nil || got.State != want || got.RequestID != "original" || reader.request != "original" {
			t.Fatal(got, reader.request, err)
		}
	}
	poll(platform.MergeReceipt{ID: "unrelated", Rejected: true}, "pending")
	poll(platform.MergeReceipt{ID: "original", Queued: true}, "queued")
	poll(platform.MergeReceipt{ID: "original", Rejected: true}, "rejected")
	if err := s.pollMerges(ctx, d, nil, open); err != nil || opens != 3 {
		t.Fatal("revisited resolved request", opens, err)
	}
	if _, err = d.db.ReserveMerge(ctx, reserved, id, true); err != nil {
		t.Fatal("rejected request still blocks a new reservation", err)
	}
}

func TestMergeFailureKeepsProjectInterval(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d, _ := reviewFixture(t)
	task, err := d.db.Task(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	task, err = d.db.Transition(ctx, task, "AwaitingMerge", "", "")
	if err != nil {
		t.Fatal(err)
	}
	id := platform.MergeIdentity{Host: d.p.Host, Repository: d.p.Repository, RepositoryID: d.p.RepositoryID, OwnerID: 2, CoderID: d.p.CoderID, ReviewerID: d.p.ReviewerID, MergerID: 88}
	task, err = d.db.ReserveMerge(ctx, task, id, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.db.SetControls(ctx, task, true, false); err != nil {
		t.Fatal(err)
	}
	// There is a durable reservation but no usable Merger registration.
	const interval = time.Minute
	d.cfg.Scheduler.Poll = interval
	s := newScheduler(1)
	now := time.Now()
	s.now = func() time.Time { return now }
	var delays []time.Duration
	s.after = func(delay time.Duration) <-chan time.Time {
		delays = append(delays, delay)
		if len(delays) == 2 {
			cancel()
			return nil
		}
		tick := make(chan time.Time, 1)
		tick <- now.Add(delay)
		return tick
	}
	var logs strings.Builder
	log := slog.New(slog.NewTextHandler(&logs, nil))
	s.pollProject(ctx, d.p.ID, d.p.Path, interval, log, func(context.Context, int64, string) (dispatcher, error) { return d, nil })
	if len(delays) != 2 || delays[0] != interval || delays[1] != interval || strings.Count(logs.String(), "daemon.merge_reconciliation_failed") != 2 || strings.Contains(logs.String(), "daemon.poll_failed") {
		t.Fatal(delays, logs.String())
	}
	if m, err := d.db.MergeIntent(t.Context(), task.ID); err != nil || m.State != "pending" {
		t.Fatal(m, err)
	}
}

type failedMergeDiscovery struct{ source }

func (failedMergeDiscovery) PollIssues(context.Context, string, []string) ([]platform.Issue, error) {
	return nil, errors.New("unrelated timeline unavailable")
}

func TestMergeRefreshSurvivesDiscoveryFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d, r := reviewFixture(t)
	r.revision.Verdict, r.ci.State = "APPROVED", "passed"
	reviewPass(t, d, "AwaitingMerge")
	task := recoveryTask(t, d)
	d.source = failedMergeDiscovery{d.source}
	s := newScheduler(1)
	var seen []Result
	s.refreshAutoMerges = func(_ context.Context, _ dispatcher, results []Result) error {
		seen = results
		return nil
	}
	s.after = func(time.Duration) <-chan time.Time {
		cancel()
		return nil
	}
	var logs strings.Builder
	log := slog.New(slog.NewTextHandler(&logs, nil))
	s.pollProject(ctx, d.p.ID, d.p.Path, time.Minute, log, func(context.Context, int64, string) (dispatcher, error) { return d, nil })
	if len(seen) != 1 || seen[0].Issue != task.Issue || seen[0].Phase != "AwaitingMerge" || seen[0].observedVersion != task.Version || !strings.Contains(logs.String(), "daemon.poll_failed") {
		t.Fatal(seen, task.Version, logs.String())
	}
}
