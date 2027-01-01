package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xiefenga/batonic/internal/config"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

type waitingMerger struct {
	*recoveryMerger
	writes        []int64
	recoveryReads int
}

func (m *waitingMerger) ConfirmMerge(ctx context.Context, w platform.MergeWrite) (bool, error) {
	m.recoveryReads++
	return m.recoveryMerger.ConfirmMerge(ctx, w)
}

func (m *waitingMerger) Submit(_ context.Context, w platform.MergeWrite) (platform.MergeReceipt, error) {
	m.writes = append(m.writes, w.PullRequest.Number)
	m.want = w
	m.merged = false
	return platform.MergeReceipt{}, context.DeadlineExceeded
}

func TestWaitingMergePass(t *testing.T) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	conflict := seedReview(ctx, t, d, c)
	d, r := trackingFixture(t, d, c)
	d.remote = syncTracking{r}
	d.cfg.Repair.MaxRounds = 1
	live := d
	source := &offlineSource{target: "main", baseline: conflict.BaselineSHA}
	d.source = queueSource{source}
	service, writer := waitingService(t, d)
	must := func(task store.Task, err error) store.Task {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	enqueue := func(task store.Task) {
		task = must(d.db.ObserveCI(ctx, task, "passed"))
		task = must(d.db.Transition(ctx, task, "AwaitingMerge", "", "open"))
		confirmation, err := service.Readiness(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		if err = service.Enqueue(ctx, confirmation, source.baseline); err != nil {
			t.Fatal(err)
		}
	}
	enqueue(conflict)
	for _, n := range []int64{41, 40} {
		task, claimed, err := d.db.Claim(ctx, d.p.ID, n)
		if err != nil || !claimed {
			t.Fatal(err)
		}
		task = must(d.db.Begin(ctx, task, "codex", t.TempDir(), source.baseline, "main"))
		task = must(d.db.SaveSession(ctx, task, "original", nil))
		task = must(d.db.StartTurn(ctx, task))
		task = must(d.db.Finish(ctx, task, store.Outcome{PullRequest: 166 + 11*(n-40), Branch: fmt.Sprintf("task-%d", n), HeadSHA: fmt.Sprintf("%040x", n)}))
		enqueue(task)
	}
	var refreshed []int64
	refresh := func(ctx context.Context, task store.Task) error {
		refreshed = append(refreshed, task.Issue)
		if task.Issue == 41 {
			current := must(d.db.ObserveCI(ctx, task, "passed"))
			current = must(d.db.Transition(ctx, current, "AwaitingMerge", "", "OPEN"))
			if current.Version != task.Version {
				t.Fatal("unchanged poll invalidated the waiting request")
			}
		}
		if !writer.merged {
			return nil
		}
		switch task.Issue {
		case 40:
			_, err := d.db.Transition(ctx, task, "Done", "merged", "closed")
			return err
		case 42:
			_, err := live.track(ctx, task, 0)
			return err
		}
		return nil
	}
	s := newScheduler(1)
	pass := func() error { return refreshAndDispatch(ctx, s, d, service, "main", refresh) }
	if err := pass(); !errors.Is(err, ErrMergeUncertain) || !slices.Equal(writer.writes, []int64{166}) || len(refreshed) != 3 {
		t.Fatal(err, writer.writes, refreshed)
	}
	if err := d.db.Close(); err != nil {
		t.Fatal(err)
	}
	d.db = openOfflineStore(t, d.home)
	live.db, service.Store = d.db, d.db
	s = newScheduler(1)
	refreshed = nil
	if err := pass(); err != nil || len(refreshed) != 3 || len(writer.writes) != 1 {
		t.Fatal("replayed uncertain write", err, refreshed, writer.writes)
	}
	refreshed = nil
	writer.merged = true
	target := advanceRemote(t, c.remote, conflict.BaselineSHA)
	source.baseline = target
	r.revision.TargetSHA, r.revision.Conflict, r.revision.Verdict, r.revision.IssueState = target, true, "APPROVED", "OPEN"
	r.ci.State = "passed"
	var peer *offlineFollowup
	live.follow = func(ctx context.Context, run store.Task, purpose, path string) (coder, error) {
		if peer != nil || purpose != "repair" || run.SyncTarget != target {
			t.Fatal("unexpected sync")
		}
		if _, err := live.workspaceEnv(ctx, run, purpose, path, nil, func(dir, ref string) error { return c.fetchCommand(ctx, dir, "main", ref).Run() }); err != nil {
			t.Fatal(err)
		}
		peer = &offlineFollowup{offlineTracking: r, run: run, restore: true, ref: agent.Reference{Agent: run.Agent, Role: agent.Coder, Workspace: path, ID: "session-A", Options: map[string]string{"mode": "native"}}}
		return syncPeer{peer}, nil
	}
	live.pushSync = func(ctx context.Context, run store.Task, sha string, allow func(context.Context) bool) error {
		if !peer.closed || !allow(ctx) || run.Branch != "topic" {
			t.Fatal("unsafe push")
		}
		r.source.pr.HeadSHA = sha
		r.revision.HeadSHA, r.revision.Verdict, r.revision.Conflict = sha, "", false
		r.ci = platform.CI{HeadSHA: sha, State: "pending"}
		return nil
	}
	if err := pass(); !errors.Is(err, ErrMergeUncertain) || !slices.Equal(writer.writes, []int64{166, 177}) || len(refreshed) != 3 {
		t.Fatal(err, writer.writes, refreshed)
	}
	after := must(d.db.Task(ctx, d.p.ID, 42))
	if after.Phase != "Reviewing" || after.HeadSHA == conflict.HeadSHA || after.Reviewed || after.CIState == "passed" {
		t.Fatal("replacement still approved", after.Phase, after.Reason)
	}
	rows, err := d.db.WaitingMerges(ctx, d.p.ID, "main")
	if err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
}

func waitingService(t *testing.T, d dispatcher) (MergeService, *waitingMerger) {
	return waitingServiceForOwner(t, d, 2)
}

func waitingServiceForOwner(t *testing.T, d dispatcher, owner int64) (MergeService, *waitingMerger) {
	id := platform.MergeIdentity{Host: d.p.Host, Repository: d.p.Repository, RepositoryID: d.p.RepositoryID, OwnerID: owner, CoderID: d.p.CoderID, ReviewerID: d.p.ReviewerID, MergerID: 88}
	writer := &waitingMerger{recoveryMerger: &recoveryMerger{t: t}}
	if err := d.db.BindMerger(t.Context(), d.p.ID, id, store.MergerBinding{BotID: id.MergerID, Generation: "test"}, ""); err != nil {
		t.Fatal(err)
	}
	service := MergeService{generation: "test", Store: d.db, Identity: id, Writer: writer, Observe: func(ctx context.Context, task store.Task) (workflow.MergeEvidence, error) {
		tip, err := d.source.BranchSHA(ctx, d.p.Repository, task.Target)
		if err != nil {
			return workflow.MergeEvidence{}, err
		}
		return workflow.MergeEvidence{TargetSHA: tip, Identity: id, Change: platform.PullRequest{Number: task.PullRequest, Branch: task.Branch, HeadSHA: task.HeadSHA, Target: task.Target}, AuthorID: id.CoderID, ApproverID: id.ReviewerID, ApprovedHead: task.HeadSHA, ChecksHead: task.HeadSHA, Authorized: true, Managed: true, OpenNonDraft: true, WriterIdle: true, RequiredChecksSatisfied: true, DiscussionsClear: true, ConflictFree: true, RequirementsVerified: true, QueuePolicyKnown: true, ConditionalDirect: true}, nil
	}}
	return service, writer
}

func TestWaitingMergeNativeQueue(t *testing.T) {
	ctx := t.Context()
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
	service, writer := waitingService(t, d)
	observe := service.Observe
	native := true
	refreshes := 0
	service.Observe = func(ctx context.Context, t store.Task) (workflow.MergeEvidence, error) {
		e, err := observe(ctx, t)
		if refreshes == 1 {
			r.source.baseline = fmt.Sprintf("%040x", 123)
		}
		e.ConditionalQueue = native
		return e, err
	}
	c, err := service.Readiness(ctx, task)
	if err != nil || !c.Preview().Queue {
		t.Fatal(err)
	}
	s := newScheduler(1)
	refresh := func(context.Context, store.Task) error {
		refreshes++
		return nil
	}
	pass := func() error { return refreshAndDispatch(ctx, s, d, service, task.Target, refresh) }
	if err = pass(); err != nil || len(writer.writes) != 0 || refreshes != 0 {
		t.Fatal("readiness authorized a merge", err)
	}
	if err = service.Enqueue(ctx, c, task.BaselineSHA); err != nil {
		t.Fatal(err)
	}
	if err = pass(); !errors.Is(err, store.ErrStale) || len(writer.writes) != 0 {
		t.Fatal("stale tip", err)
	}
	native = false
	if err = pass(); err != nil || len(writer.writes) != 0 {
		t.Fatal("changed from queue to direct", err)
	}
	native = true
	if err = pass(); !errors.Is(err, ErrMergeUncertain) || len(writer.writes) != 1 || !writer.want.Queue || refreshes != 3 {
		t.Fatal("queue not preserved", err, refreshes)
	}
	if err = pass(); err != nil || len(writer.writes) != 1 {
		t.Fatal("lost queue receipt replay", err)
	}
}

func TestWithdrawalDuringRefresh(t *testing.T) {
	ctx := t.Context()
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
	service, writer := waitingService(t, d)
	c, err := service.Readiness(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.Enqueue(ctx, c, task.BaselineSHA); err != nil {
		t.Fatal(err)
	}
	rows, err := d.db.WaitingMerges(ctx, d.p.ID, task.Target)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	refresh := func(ctx context.Context, tracked store.Task) error {
		_, err := d.db.WithdrawWaitingMerge(ctx, tracked, rows[0])
		return err
	}
	if err = refreshAndDispatch(ctx, newScheduler(1), d, service, task.Target, refresh); err != nil {
		t.Fatal(err)
	}
	if err = service.Enqueue(ctx, c, task.BaselineSHA); !errors.Is(err, store.ErrStale) {
		t.Fatal(err)
	}
	if _, err = d.db.MergeIntent(ctx, task.ID); !errors.Is(err, store.ErrNotFound) || len(writer.writes) != 0 {
		t.Fatal("withdrawn request submitted", err)
	}
}

func TestPollMerges(t *testing.T) {
	ctx := t.Context()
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
	service, writer := waitingService(t, d)
	c, err := service.Readiness(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.Enqueue(ctx, c, task.BaselineSHA); err != nil {
		t.Fatal(err)
	}
	var versions []int64
	open := func(_ context.Context, _ *store.Store, _ string, _ int64, auth MergeAuthorization) (MergeService, error) {
		client := service
		client.reader = writer
		if auth == nil {
			client.Writer = nil
			client.Observe = nil
			return client, nil
		}
		client.current = func(ctx context.Context, observed store.Task, w platform.MergeWrite) bool {
			versions = append(versions, observed.Version)
			stale := observed
			stale.HeadSHA = "replacement"
			if _, ok := auth(ctx, stale); ok {
				return false
			}
			method, ok := auth(ctx, observed)
			return ok && method == w.Method
		}
		return client, nil
	}
	if err = os.WriteFile(filepath.Join(d.home, "config.yaml"), []byte("merge: {mode: confirm}"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(d.home, d.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	poll := func(results ...Result) error {
		s := newScheduler(1)
		s.settings = map[int64]projectSettings{d.p.ID: {cfg: cfg, observations: &observationPolicy{}}}
		return s.pollMerges(ctx, d, results, open)
	}
	if err = poll(); err != nil || len(writer.writes) != 0 {
		t.Fatal("missed refresh", err)
	}
	staleResult := result(task)
	staleResult.observedVersion--
	if err = poll(staleResult); err != nil || len(writer.writes) != 0 {
		t.Fatal("stale observation", err)
	}
	d.live = newLiveProjectPoll(nil)
	d.live.retries[task.Issue] = readRetry{}
	if err = poll(result(task)); err != nil || len(writer.writes) != 0 {
		t.Fatal("pending retry", err)
	}
	delete(d.live.retries, task.Issue)
	if err = poll(result(task)); !errors.Is(err, ErrMergeUncertain) || len(writer.writes) != 1 || !slices.Equal(versions, []int64{task.Version, task.Version + 1}) {
		t.Fatal(err, versions, writer.writes)
	}
	// Each restart gets a read-only service. Check the original intent
	// once per poll until it settles, then stop querying the provider.
	for _, wantReads := range []int{1, 2, 2} {
		if err = poll(); err != nil || len(writer.writes) != 1 || writer.recoveryReads != wantReads {
			t.Fatal("recovery", err, writer.writes, writer.recoveryReads, wantReads)
		}
		writer.merged = true
	}
	if targets, err := d.db.MergeTargets(ctx, d.p.ID); err != nil || len(targets) != 0 {
		t.Fatal(targets, err)
	}
}

// Simulate a tracking pass before the scheduler consumes the refreshed rows.
func refreshAndDispatch(ctx context.Context, s *scheduler, d dispatcher, service MergeService, target string, refresh func(context.Context, store.Task) error) error {
	rows, err := d.db.WaitingMerges(ctx, d.p.ID, target)
	if err != nil {
		return err
	}
	var results []Result
	if len(rows) > 0 {
		tracked, err := d.db.ListTracked(ctx, d.p.ID)
		if err != nil {
			return err
		}
		for _, task := range tracked {
			if task.Target == target && !task.Revoked {
				if err = refresh(ctx, task); err != nil {
					return err
				}
				current, err := d.db.Task(ctx, d.p.ID, task.Issue)
				if err != nil {
					return err
				}
				results = append(results, result(current))
			}
		}
	}
	return s.pollMerges(ctx, d, results, func(context.Context, *store.Store, string, int64, MergeAuthorization) (MergeService, error) {
		return service, nil
	})
}

func TestPollMergeConsentWithdrawal(t *testing.T) {
	ctx := t.Context()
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
	service, writer := waitingService(t, d)
	c, err := service.Readiness(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	s := newScheduler(1)
	d.live = newLiveProjectPoll(nil)
	d.live.retries[task.Issue] = readRetry{}
	s.refreshAutoMerges = func(_ context.Context, _ dispatcher, results []Result) error {
		if len(results) != 0 {
			t.Fatal("stale retry sent to consent hook")
		}
		return nil
	}
	if err = s.pollMerges(ctx, d, []Result{result(task)}, NewMergeService); err != nil {
		t.Fatal(err)
	}
	delete(d.live.retries, task.Issue)
	if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	for i := int64(0); i < 3; i++ {
		if err := d.db.SetAutoMergeConsent(ctx, task, i, "squash", i != 1); err != nil {
			t.Fatal(err)
		}
	}
	s.refreshAutoMerges = func(ctx context.Context, d dispatcher, results []Result) error {
		if len(results) != 1 {
			return store.ErrStale
		}
		return service.EnqueueAutomatic(ctx, c, task.BaselineSHA, 3)
	}
	var versions []int64
	s.authorizeAutoMerge = func(_ context.Context, _ *store.Store, _ string, t store.Task, revision int64) (string, bool) {
		versions = append(versions, t.Version)
		return "squash", revision == 3 && t.Version == task.Version
	}
	err = s.pollMerges(ctx, d, []Result{result(task)}, func(_ context.Context, _ *store.Store, _ string, _ int64, auth MergeAuthorization) (MergeService, error) {
		service.current = func(ctx context.Context, t store.Task, w platform.MergeWrite) bool {
			method, ok := auth(ctx, t)
			return ok && method == w.Method
		}
		return service, nil
	})
	if _, refused := MergeRefusalReason(err); !refused || len(writer.writes) != 0 || !slices.Equal(versions, []int64{task.Version, task.Version + 1}) {
		t.Fatal(err, versions, writer.writes)
	}
	m, err := d.db.MergeIntent(ctx, task.ID)
	if err != nil || m.State != "rejected" || !m.Automatic || m.ConsentRevision != 3 {
		t.Fatal(m, err)
	}
}

func TestWaitingMergeCancellationBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		writes      int
	}{
		{"before dispatch", "rejected", 0},
		{"during dispatch", "pending", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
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
			service, _ := waitingService(t, d)
			c, err := service.Readiness(ctx, task)
			if err != nil {
				t.Fatal(err)
			}
			if err = service.Enqueue(ctx, c, c.targetSHA); err != nil {
				t.Fatal(err)
			}
			dispatch, cancel := context.WithCancel(ctx)
			defer cancel()
			observe := service.Observe
			service.Observe = func(ctx context.Context, current store.Task) (workflow.MergeEvidence, error) {
				if current.Version == task.Version+1 && tc.writes == 0 {
					cancel()
					return workflow.MergeEvidence{}, ctx.Err()
				}
				return observe(ctx, current)
			}
			writes := 0
			service.Writer = testMergeWriter(func(ctx context.Context, _ platform.MergeWrite) error {
				writes++
				cancel()
				return ctx.Err()
			})
			err = newScheduler(1).pollMerges(dispatch, d, []Result{result(task)}, func(context.Context, *store.Store, string, int64, MergeAuthorization) (MergeService, error) {
				return service, nil
			})
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrMergeUncertain) != (tc.writes == 1) || writes != tc.writes {
				t.Fatal(err, writes)
			}
			if err = d.db.Close(); err != nil {
				t.Fatal(err)
			}
			db := openOfflineStore(t, d.home)
			m, err := db.MergeIntent(ctx, task.ID)
			if err != nil || m.Version != task.Version+1 || m.State != tc.state {
				t.Fatal(m, err)
			}
			if rows, err := db.WaitingMerges(ctx, d.p.ID, task.Target); err != nil || len(rows) != 0 {
				t.Fatal(rows, err)
			}
			if targets, err := db.MergeTargets(ctx, d.p.ID); err != nil || len(targets) != tc.writes {
				t.Fatal(targets, err)
			}
		})
	}
}

func TestMergeRefreshFiltersIndividualReads(t *testing.T) {
	d, _ := reviewFixture(t)
	d.live = newLiveProjectPoll(nil)
	d.live.retries[41] = readRetry{}
	results := []Result{
		{Issue: 40, PullRequest: 5, Phase: "AwaitingMerge"}, // failed read
		{Issue: 41, PullRequest: 6, Phase: "AwaitingMerge", observedVersion: 2},
		{Issue: 42, PullRequest: 7, Phase: "AwaitingMerge", observedVersion: 3},
	}
	s := newScheduler(1)
	calls := 0
	s.refreshAutoMerges = func(_ context.Context, _ dispatcher, fresh []Result) error {
		calls++
		if !slices.Equal(fresh, results[2:]) {
			t.Fatal(fresh)
		}
		return nil
	}
	d.observations = &observationPolicy{expired: make(chan struct{})}
	if err := s.pollMerges(t.Context(), d, results, NewMergeService); err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
	close(d.observations.expired)
	if err := s.pollMerges(t.Context(), d, results, NewMergeService); err != nil || calls != 1 {
		t.Fatal("stale policy reached consent", err, calls)
	}
}

func automaticFixture(t *testing.T, lab bool) (dispatcher, int64) {
	t.Helper()
	if !lab {
		d, r := reviewFixture(t)
		d.source = queueSource{r.source}
		return d, 2
	}
	ctx, home := t.Context(), t.TempDir()
	db, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p := offlineLabProject(t, "https://gitlab.example")
	p.AllowHTTP = false
	p.AllowAdvertisedOriginMismatch = false
	p.ID, err = db.RegisterGitLab(ctx, p, "")
	if err != nil {
		t.Fatal(err)
	}
	source := &offlineSource{target: "main", baseline: fmt.Sprintf("%040x", 123)}
	d := dispatcher{db: db, home: home, source: queueSource{source}, p: project{ID: p.ID, RepositoryID: p.ProjectID, Host: p.Host, Repository: p.Repository, Path: p.Path, CoderID: p.Coder.ID, ReviewerID: p.Reviewer.ID}}
	task, claimed, err := db.Claim(ctx, p.ID, 42)
	if err != nil || !claimed {
		t.Fatal(err)
	}
	must := func(task store.Task, err error) store.Task {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	task = must(db.Begin(ctx, task, "codex", t.TempDir(), source.baseline, source.target))
	task = must(db.SaveSession(ctx, task, "original", nil))
	task = must(db.StartTurn(ctx, task))
	must(db.Finish(ctx, task, store.Outcome{PullRequest: 7, Branch: "topic", HeadSHA: fmt.Sprintf("%040x", 456)}))
	return d, p.OwnerID
}

func TestCombinedAutoQueue(t *testing.T) {
	t.Run("GitHub", func(t *testing.T) { combinedAutoQueue(t, false) })
	t.Run("GitLab", func(t *testing.T) { combinedAutoQueue(t, true) })
}

func combinedAutoQueue(t *testing.T, lab bool) {
	for _, scenario := range []string{"manual", "confirm", "off", "disable", "project manual", "task opt-in", "late withdrawal", "inherited", "stale target", "changed head", "single confirmation", "confirm to auto", "direct to queue"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			d, owner := automaticFixture(t, lab)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			task, err := d.db.Task(ctx, d.p.ID, 42)
			check(err)
			task, err = d.db.Transition(ctx, task, "AwaitingMerge", "", "")
			check(err)
			check(d.db.SetEnabled(ctx, d.p.Path, true))
			service, writer := waitingServiceForOwner(t, d, owner)
			s := newScheduler(1)
			load := func(mode string) {
				check(os.WriteFile(filepath.Join(d.home, "config.yaml"), []byte("merge: {mode: "+mode+"}"), 0600))
				cfg, err := config.Load(d.home, d.p.ID)
				check(err)
				s.settings = map[int64]projectSettings{d.p.ID: {cfg: cfg, observations: &observationPolicy{expired: make(chan struct{})}}}
			}
			load("auto")
			if scenario == "manual" || scenario == "confirm" {
				load(scenario)
			}
			if scenario == "task opt-in" {
				load("manual")
				check(d.db.SetAutoMergeConsent(ctx, task, 0, "squash", true))
			}
			open := func(_ context.Context, _ *store.Store, _ string, _ int64, auth MergeAuthorization) (MergeService, error) {
				client := service
				client.reader = writer
				if auth == nil {
					client.Writer = nil
					client.Observe = nil
					return client, nil
				}
				client.current = func(ctx context.Context, current store.Task, w platform.MergeWrite) bool {
					if scenario == "late withdrawal" && current.Version > task.Version {
						if err := d.db.SetAutoMergeConsent(ctx, current, 0, "", false); err != nil {
							t.Error(err)
							return false
						}
					}
					method, ok := auth(ctx, current)
					return ok && method == w.Method
				}
				return client, nil
			}
			s.installAutoMerge(open)
			queue := func(n int) {
				t.Helper()
				rows, err := d.db.WaitingMerges(ctx, d.p.ID, task.Target)
				if err != nil || len(rows) != n {
					t.Fatalf("want %d waiting, got %+v %v", n, rows, err)
				}
			}
			if scenario == "single confirmation" || scenario == "confirm to auto" {
				load("confirm")
				c, err := service.Readiness(ctx, task)
				check(err)
				check(service.Enqueue(ctx, c, task.BaselineSHA))
				if scenario == "single confirmation" {
					check(d.db.SetAutoMergeConsent(ctx, task, 0, "", false))
					check(s.refreshAutoMerges(ctx, d, []Result{result(task)}))
					queue(1)
					return
				}
				// Editing settings without accepting the reload cannot invalidate a confirmation.
				check(os.WriteFile(filepath.Join(d.home, "config.yaml"), []byte("merge: {mode: auto}"), 0600))
				check(s.refreshAutoMerges(ctx, d, []Result{result(task)}))
				queue(1)
				load("auto")
			}
			if scenario == "direct to queue" || scenario == "confirm to auto" {
				if scenario == "direct to queue" {
					check(s.refreshAutoMerges(ctx, d, []Result{result(task)}))
					queue(1)
					observe := service.Observe
					service.Observe = func(ctx context.Context, current store.Task) (workflow.MergeEvidence, error) {
						e, err := observe(ctx, current)
						e.ConditionalQueue = true
						return e, err
					}
				}
				check(s.pollMerges(ctx, d, []Result{result(task)}, open))
				queue(0)
				check(s.pollMerges(ctx, d, []Result{result(task)}, open))
				queue(0)
				if len(writer.writes) != 0 {
					t.Fatal("submitted stale operation")
				}
				current, err := d.db.Task(ctx, d.p.ID, task.Issue)
				check(err)
				check(s.refreshAutoMerges(ctx, d, []Result{result(current)}))
				queue(1)
				rows, err := d.db.WaitingMerges(ctx, d.p.ID, task.Target)
				check(err)
				if !rows[0].Automatic || rows[0].Write.Queue != (scenario == "direct to queue") || rows[0].Version == task.Version {
					t.Fatal(rows)
				}
				return
			}
			if scenario == "stale target" {
				observe := service.Observe
				service.Observe = func(ctx context.Context, current store.Task) (workflow.MergeEvidence, error) {
					e, err := observe(ctx, current)
					e.TargetSHA = task.HeadSHA
					return e, err
				}
				check(s.pollMerges(ctx, d, []Result{result(task)}, open))
				queue(0)
				if len(writer.writes) != 0 {
					t.Fatal(writer.writes)
				}
				return
			}
			check(s.refreshAutoMerges(ctx, d, []Result{result(task)}))
			if scenario == "manual" || scenario == "confirm" {
				queue(0)
				return
			}
			queue(1)
			if scenario == "task opt-in" {
				check(d.db.SetAutoMergeConsent(ctx, task, 1, "squash", true))
				queue(1)
			}
			switch scenario {
			case "off":
				rows, err := d.db.WaitingMerges(ctx, d.p.ID, task.Target)
				check(err)
				check(d.db.SetAutoMergeConsent(ctx, task, 0, "", false))
				if err := d.db.WaitForAutomaticMerge(ctx, task, rows[0].Write, task.BaselineSHA, "test", 0); !errors.Is(err, store.ErrStale) {
					t.Fatal(err)
				}
			case "disable":
				check(d.db.SetEnabled(ctx, d.p.Path, false))
			case "changed head":
				observe := service.Observe
				service.Observe = func(ctx context.Context, current store.Task) (workflow.MergeEvidence, error) {
					e, err := observe(ctx, current)
					e.Change.HeadSHA = task.BaselineSHA
					return e, err
				}
				check(s.pollMerges(ctx, d, []Result{result(task)}, open))
				if len(writer.writes) != 0 {
					t.Fatal("submitted a changed head")
				}
				return
			case "project manual":
				load("manual")
			default:
				err = s.pollMerges(ctx, d, []Result{result(task)}, open)
				if scenario == "late withdrawal" {
					if _, ok := MergeRefusalReason(err); !ok || len(writer.writes) != 0 {
						t.Fatal(err, writer.writes)
					}
				} else {
					if !errors.Is(err, ErrMergeUncertain) || len(writer.writes) != 1 {
						t.Fatal(err, writer.writes)
					}
					current, err := d.db.Task(ctx, d.p.ID, task.Issue)
					check(err)
					check(s.pollMerges(ctx, d, []Result{result(current)}, open))
					if len(writer.writes) != 1 {
						t.Fatal("replayed")
					}
				}
				queue(0)
				return
			}
			check(s.pollMerges(ctx, d, nil, open))
			queue(0)
			if len(writer.writes) != 0 {
				t.Fatal(writer.writes)
			}
		})
	}
}
