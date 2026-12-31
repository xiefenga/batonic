package daemon

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

type dependencySource struct {
	*offlineSource
	links   map[int64][]int64
	counts  map[int64]int
	changes map[int64][]platform.ClosingChange
	failure error
}

func (s *dependencySource) Blockers(_ context.Context, _ string, n int64) ([]platform.Dependency, error) {
	var refs []platform.Dependency
	for _, v := range s.links[n] {
		refs = append(refs, platform.Dependency{Number: v, ID: 58 + v, BlockedBy: s.counts[v]})
	}
	return refs, s.failure
}
func (s *dependencySource) ClosingChanges(_ context.Context, _ string, ref platform.Dependency) ([]platform.ClosingChange, error) {
	return s.changes[ref.Number], nil
}

type independentSource struct{ *dependencySource }

func (s independentSource) PollIssues(context.Context, string, []string) ([]platform.Issue, error) {
	return []platform.Issue{s.issue, s.issue, queuedIssue(43).issue}, nil
}
func (s independentSource) RecheckIssue(ctx context.Context, repo string, n int64, labels []string) (platform.Issue, error) {
	if n == 43 {
		return queuedIssue(n).issue, nil
	}
	return s.offlineSource.RecheckIssue(ctx, repo, n, labels)
}
func (s independentSource) DiscoverPullRequest(ctx context.Context, repo string, n int64, target, branch, sha string) (*platform.PullRequest, error) {
	if n == 43 {
		return nil, nil
	}
	return s.offlineSource.DiscoverPullRequest(ctx, repo, n, target, branch, sha)
}

func TestDependencyRestartAndDispatch(t *testing.T) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	src := &dependencySource{offlineSource: c.source, links: map[int64][]int64{42: {41, 41}}}
	d.source = independentSource{src}
	d.cfg.Scheduler.Global = 1
	start := d.start
	independent := 0
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		if task.Issue == 43 {
			independent++
			return nil, errors.New("independent launch")
		}
		return start(ctx, task)
	}
	results, err := d.run(ctx, 0, Resume{})
	if err != nil || len(results) != 2 || results[0].Phase != "Waiting" || results[0].Reason != "awaiting merge #41" || independent != 1 || c.starts != 0 {
		t.Fatal(results, err, independent)
	}
	status, err := store.ReadStatus(ctx, d.home, false, 42)
	if err != nil || len(status) != 1 || status[0].Phase != "Waiting" || status[0].Reason != results[0].Reason || status[0].RunID != 0 || status[0].Workspace != "" || status[0].RepairRounds != 0 {
		t.Fatal(status, err)
	}
	d.db = openOfflineStore(t, d.home)
	if _, err = d.run(ctx, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	task, err := d.db.Task(ctx, d.p.ID, 42)
	if err != nil || task.Version != status[0].Version {
		t.Fatal(task, err)
	}
	acceptanceGit(t, c.remote, "commit", "--allow-empty", "-m", "merged API")
	src.baseline = acceptanceGit(t, c.remote, "rev-parse", "HEAD")
	src.changes = map[int64][]platform.ClosingChange{41: {{Number: 8, Target: "main", Merged: true}}}
	c.after = func(c *offlineCoder) {
		if acceptanceGit(t, c.task.Workspace, "rev-parse", "HEAD") != src.baseline {
			t.Error("stale target")
		}
		c.publish()
	}
	results, err = d.run(ctx, 42, Resume{})
	if err != nil || len(results) != 1 || results[0].Phase != "Reviewing" || c.starts != 1 || c.task.BaselineSHA != src.baseline {
		t.Fatal(results, err, c.starts)
	}
	if _, err = d.poll(ctx, 42); err != nil || c.starts != 1 {
		t.Fatal(err, c.starts)
	}
}

func TestDependencyGraphAndControls(t *testing.T) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	src := &dependencySource{offlineSource: c.source, links: map[int64][]int64{42: {42}}}
	d.source = src
	check := func(want string) {
		t.Helper()
		results, err := d.run(ctx, 42, Resume{})
		if err != nil || len(results) != 1 || results[0].Phase != "Waiting" || results[0].Reason != want || c.starts != 0 {
			t.Fatal(results, err)
		}
	}
	src.issue.BlockedBy = 2
	check("evidence unavailable #42")
	src.issue.BlockedBy = 0
	check("cycle #42 → #42")
	src.links = map[int64][]int64{42: {41, 40}, 41: {39}, 40: {39}, 39: {41}}
	check("cycle #41 → #39 → #41")
	delete(src.links, 39)
	merged := platform.ClosingChange{Number: 1, Target: "main", Merged: true}
	src.changes = map[int64][]platform.ClosingChange{41: {merged, merged}, 40: {merged}, 39: {{Number: 3, Target: "main"}}}
	src.counts = map[int64]int{41: 2}
	src.links[41] = []int64{39, 39}
	check("evidence unavailable #41")
	src.counts = nil
	check("awaiting merge #39")
	src.changes[39] = []platform.ClosingChange{{Number: 3, Target: "release", Merged: true}}
	check("wrong target #39")
	src.changes[39] = append(src.changes[39], merged)
	check("ambiguous changes #39")
	task, err := d.db.Task(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	paused, err := d.db.SetControls(ctx, task, true, false)
	if err != nil {
		t.Fatal(err)
	}
	src.links = nil
	src.failure = nil
	if _, err = d.run(ctx, 42, Resume{}); err != nil || c.starts != 0 {
		t.Fatal(err)
	}
	if _, err = d.db.SetControls(ctx, paused, false, true); err != nil {
		t.Fatal(err)
	}
	if _, err = d.run(ctx, 42, Resume{}); err != nil || c.starts != 0 {
		t.Fatal(err)
	}
}

func TestDependencyAddedWhileQueued(t *testing.T) {
	d, c := acceptanceFixture(t, "main")
	src := &dependencySource{offlineSource: c.source}
	d.source = src
	item := candidate{issue: src.issue}
	if r, err := d.screen(t.Context(), item, 0); err != nil || r.Phase != "" {
		t.Fatal(r, err)
	}
	src.links = map[int64][]int64{42: {41}}
	r, err := d.process(t.Context(), &item, 0)
	if err != nil || r.Phase != "Waiting" || !strings.Contains(r.Reason, "#41") || c.starts != 0 {
		t.Fatal(r, err)
	}
	src.links = nil
	c.after = func(c *offlineCoder) { c.publish() }
	if _, err = d.run(t.Context(), 42, Resume{}); err != nil || c.starts != 1 {
		t.Fatal(err, c.starts)
	}
}

func TestDependencyWaitNeedsNoCapacity(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	d := offlineProject(t)
	d.source = independentSource{&dependencySource{
		offlineSource: &offlineSource{issue: platform.Issue{Number: 42, ID: 100, Eligible: true}, target: "main", baseline: strings.Repeat("a", 40)},
		links:         map[int64][]int64{42: {41}},
	}}
	started := make(chan struct{})
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		if task.Issue != 43 {
			t.Error("unexpected launch", task.Issue)
		}
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s := newScheduler(1)
	jobs := s.submit(ctx, d, []candidate{queuedIssue(43)})
	defer func() { cancel(); receive(t, jobs[0].done) }()
	receive(t, started)
	poll, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	results, err := s.pass(poll, d, 42, Resume{})
	if err != nil || len(results) != 1 || results[0].Phase != "Waiting" {
		t.Fatal(results, err)
	}
}

type slowDependencySource struct {
	queueSource
	release chan struct{}
}

func (s slowDependencySource) Blockers(ctx context.Context, _ string, n int64) ([]platform.Dependency, error) {
	if n != 1 {
		return nil, nil
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.release:
		return nil, platform.ErrPermission
	}
}

func TestDependencyScreeningDoesNotDelayReadyJobs(t *testing.T) {
	t.Run("live", func(t *testing.T) { testDependencyScreening(t, true) })
	t.Run("manual", func(t *testing.T) { testDependencyScreening(t, false) })
}

func testDependencyScreening(t *testing.T, live bool) {
	for _, slowFirst := range []bool{true, false} {
		d := offlineProject(t)
		release := make(chan struct{})
		d.source = slowDependencySource{queueSource{&offlineSource{target: "main", baseline: strings.Repeat("a", 40)}}, release}
		d.start = func(_ context.Context, task store.Task) (coder, error) {
			if task.Issue != 2 {
				t.Error("wrong launch", task.Issue)
			}
			close(release)
			return nil, errors.New("independent launch")
		}
		items := []candidate{queuedIssue(1), queuedIssue(2)}
		if !slowFirst {
			items[0], items[1] = items[1], items[0]
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		if live {
			d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
		}
		results, err := newScheduler(1).schedule(ctx, d, items)
		cancel()
		if live {
			for _, j := range d.live.jobs {
				receive(t, j.done)
			}
		}
		if err != nil || len(results) != 2 {
			t.Fatal(results, err)
		}
		for k, r := range results {
			if r.Issue != items[k].issue.Number || r.Issue == 1 && (r.Phase != "Blocked" || r.Reason != "permission") || r.Issue == 2 && r.Phase == "Waiting" {
				t.Fatal(results)
			}
		}
	}
}

func TestDependencyAddedBeforeStartupRetry(t *testing.T) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	src := &dependencySource{offlineSource: c.source}
	d.source = src
	start := d.start
	d.start = func(context.Context, store.Task) (coder, error) { return nil, errors.New("startup failed") }
	if _, err := d.run(ctx, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	retry := failedStartup(t, d.home, store.StartupLaunch)
	d.start = start
	c.after = (*offlineCoder).publish
	src.links = map[int64][]int64{42: {41}}
	s := newScheduler(1)
	waits := 0
	s.after = func(time.Duration) <-chan time.Time { waits++; return time.After(0) }
	check := func(reason string) {
		t.Helper()
		out, err := s.pass(ctx, d, 42, retry)
		if err != nil || len(out) != 1 || out[0].Phase != "Waiting" || out[0].Reason != reason || c.starts != 0 {
			t.Fatal(out, err, c.starts)
		}
		current, err := d.db.Task(ctx, d.p.ID, 42)
		if err != nil || current.RunID != retry.Run || current.Version != retry.Version || current.Reason != store.StartupLaunch || current.BaselineSHA != retry.SHA || current.Turns != 0 {
			t.Fatal("retry state changed", current, err)
		}
	}
	check("awaiting merge #41")
	src.failure = platform.ErrTransient
	check("evidence unavailable #42")
	if waits != d.cfg.Execution.MaxRetries {
		t.Fatal(waits)
	}
	src.failure = nil
	src.links = nil
	out, err := s.pass(ctx, d, 42, retry)
	if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || c.starts != 1 || c.turns != 1 {
		t.Fatal(out, err, c.starts, c.turns)
	}
	rejectStartup(t, d, retry)
}

type editedDependencies struct {
	*dependencySource
	reads, changeAt int
}

func (s *editedDependencies) RecheckIssue(ctx context.Context, repo string, n int64, labels []string) (platform.Issue, error) {
	s.reads++
	if s.reads == s.changeAt {
		s.issue.Body = "new acceptance criteria"
		s.links = map[int64][]int64{42: {41}}
	}
	return s.offlineSource.RecheckIssue(ctx, repo, n, labels)
}

func TestEditedDependencyAfterReservation(t *testing.T) {
	for _, mode := range []string{"initial", "fetch before", "fetch after"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d, c := acceptanceFixture(t, "main")
			src := &editedDependencies{dependencySource: &dependencySource{offlineSource: c.source}, changeAt: 1}
			if mode != "initial" {
				start := d.start
				d.start = transientStart(d)
				if _, err := d.run(ctx, 42, Resume{}); err != nil {
					t.Fatal(err)
				}
				failed := recoveryTask(t, d)
				d.start = start
				d.now = func() time.Time { return time.UnixMilli(failed.FetchDue) }
				src.changeAt = 2
				if mode == "fetch after" {
					src.changeAt = 3
				}
			}
			d.source = src
			c.after = (*offlineCoder).publish
			out, err := d.run(ctx, 42, Resume{})
			if err != nil || len(out) != 1 || out[0].Phase != "Waiting" || out[0].Reason != "awaiting merge #41" || c.starts != 0 {
				t.Fatal(out, err, c.starts, src.reads)
			}
			d = reopenPoll(t, d)
			waiting := recoveryTask(t, d)
			if waiting.FetchAttempt != 0 || waiting.Turns != 0 || mode == "initial" && (!waiting.Pending || waiting.Reason != "awaiting merge #41") {
				t.Fatal(waiting)
			}
			src.links = nil
			out, err = d.run(ctx, 42, Resume{})
			if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || c.starts != 1 || c.writes != 1 {
				t.Fatal(out, err, c.starts)
			}
		})
	}
}
