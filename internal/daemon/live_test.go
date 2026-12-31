package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
)

type liveSource struct {
	queueSource
	n               int64
	entered, resume chan struct{}
}

func (s *liveSource) RecheckIssue(ctx context.Context, repo string, n int64, labels []string) (platform.Issue, error) {
	if n == 42 && s.entered != nil {
		close(s.entered)
		select {
		case <-ctx.Done():
			return platform.Issue{}, ctx.Err()
		case <-s.resume:
		}
		s.entered = nil
	}
	return s.queueSource.RecheckIssue(ctx, repo, n, labels)
}

func (s *liveSource) PollIssues(context.Context, string, []string) ([]platform.Issue, error) {
	var out []platform.Issue
	for i := int64(1); i <= s.n; i++ {
		out = append(out, queuedIssue(i).issue)
	}
	return out, nil
}

type liveGates struct{ *gates }

func (g liveGates) ObservePullRequest(_ context.Context, _ string, issue, _, _ int64, _, _ string) (platform.Revision, error) {
	r := g.r
	r.TargetSHA = r.BaseSHA
	r.Merged = issue == 43
	return r, nil
}

func TestLivePollingAtCapacity(t *testing.T) {
	for _, provider := range []string{"github", "gitlab"} {
		t.Run(provider, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d := offlineProject(t)
			f := &labFixture{t: t, base: strings.Repeat("a", 40), head: strings.Repeat("b", 40), pendingCI: true}
			src := &liveSource{queueSource: queueSource{&offlineSource{target: "main", baseline: f.base, pr: &platform.PullRequest{HeadSHA: f.head}}}, n: 2}
			starts := make(chan int64, 8)
			release := make(chan struct{})
			d.start = func(ctx context.Context, task store.Task) (coder, error) {
				starts <- task.Issue
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil, errors.New("offline")
			}
			if provider == "gitlab" {
				server := httptest.NewServer(f)
				defer server.Close()
				p := offlineLabProject(t, server.URL)
				var err error
				p.ID, err = d.db.RegisterGitLab(ctx, p, "")
				if err != nil {
					t.Fatal(err)
				}
				reader, err := gitlab.NewReader(p.Binding("Coder"), "fixture-Coder", "implement")
				if err != nil {
					t.Fatal(err)
				}
				d.p = project{ID: p.ID, Path: p.Path, RepositoryID: p.ProjectID, Host: p.Host, Repository: p.Repository, CoderID: p.Coder.ID, ReviewerID: p.Reviewer.ID}
				d.lab = &gitLabSource{Reader: reader, project: p, db: d.db, launch: func(_ dispatcher, ctx context.Context, task store.Task, _, _ string) (coder, error) {
					return d.start(ctx, task)
				}}
			}
			d.source = src
			g := &gates{r: platform.Revision{BaseSHA: f.base, HeadSHA: f.head, IssueState: "OPEN"}, ci: platform.CI{HeadSHA: f.head, State: "pending"}}
			d.remote = liveGates{g}
			s := newScheduler(2)
			ticks := make(chan time.Time, 1)
			delays := make(chan time.Duration, 1)
			s.after = func(delay time.Duration) <-chan time.Time { delays <- delay; return ticks }
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.pollProject(ctx, d.p.ID, d.p.Path, d.cfg.Scheduler.Poll, slog.New(slog.DiscardHandler), func(context.Context, int64, string) (dispatcher, error) { return d, nil })
			}()
			defer func() { cancel(); receive(t, done) }()
			receive(t, delays)
			a, b := receive(t, starts), receive(t, starts)
			if a+b != 3 || a == b {
				t.Fatal(a, b)
			}
			task := func(n int64) store.Task {
				v, err := d.db.Task(ctx, d.p.ID, n)
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			first, second := task(a), task(b)
			seed := func(n int64) {
				path, err := d.tree(n).CodingPath(ctx, f.base)
				if err != nil {
					t.Fatal(err)
				}
				claimed, ok, err := d.claimTask(ctx, n)
				if err != nil || !ok {
					t.Fatal(err)
				}
				run := publishedRun(ctx, t, d, &offlineCoder{t: t, source: src.offlineSource}, claimed, path)
				if _, err = d.db.Finish(ctx, run, store.Outcome{Branch: "topic", HeadSHA: f.head, PullRequest: n - 35}); err != nil {
					t.Fatal(err)
				}
			}
			seed(42)
			// Delay authorization across two controls. Even though the task
			// is runnable again, the old observation must lose its CAS.
			entered := make(chan struct{})
			src.entered, src.resume = entered, make(chan struct{})
			ticks <- time.Now()
			receive(t, entered)
			paused, err := d.db.SetControls(ctx, task(42), true, false)
			if err != nil {
				t.Fatal(err)
			}
			resumed, err := d.db.SetControls(ctx, paused, false, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(delays) != 0 {
				t.Fatal("overlapping observation")
			}
			close(src.resume)
			if delay := receive(t, delays); delay != 2*d.cfg.Scheduler.Poll || task(42).Version != resumed.Version {
				t.Fatal("stale observation", delay, task(42))
			}

			advance := func() {
				t.Helper()
				ticks <- time.Now()
				if delay := receive(t, delays); delay <= 0 || delay > d.cfg.Scheduler.Poll {
					t.Fatal(delay)
				}
			}
			advance()
			if v := task(42); v.CIState != "pending" || v.Phase != "Reviewing" {
				t.Fatal(v)
			}
			src.n = 3
			if provider == "github" {
				seed(43)
				g.r.Verdict = "APPROVED"
				g.ci.State = "passed"
			} else {
				f.mu.Lock()
				f.merged = true
				f.mu.Unlock()
			}
			advance()
			// Distinct ticks establish admission order independently of
			// parallel dependency read completion.
			src.n = 4
			advance()
			if v := task(4); !v.Pending || v.RunID != 0 {
				t.Fatal(v)
			}
			if provider == "github" {
				view, err := store.ReadDashboard(ctx, d.home, 42)
				if err != nil || len(view.Tasks) != 1 || view.Tasks[0].Review != "approved" || task(42).CIState != "passed" || task(42).Phase != "AwaitingMerge" || task(43).Phase != "Done" {
					t.Fatal(view, err, task(42), task(43))
				}
			} else if v := task(42); v.Phase != "Done" {
				t.Fatal(v)
			}
			if v := task(3); !v.Pending || v.RunID != 0 || len(starts) != 0 || task(a).Version != first.Version || task(b).Version != second.Version {
				t.Fatal(v)
			}
			release <- struct{}{}
			if n := receive(t, starts); n != 3 {
				t.Fatal(n)
			}
			cancel()
			receive(t, done)
			if s.active != 0 || len(s.projects) != 0 || len(starts) != 0 {
				t.Fatal("shutdown left live jobs")
			}

			// A fresh scheduler recovers the durable pending claim once.
			restarted, stop := context.WithCancel(t.Context())
			s2 := newScheduler(2)
			joined := make(chan struct{})
			go func() {
				defer close(joined)
				s2.pollProject(restarted, d.p.ID, d.p.Path, d.cfg.Scheduler.Poll, slog.New(slog.DiscardHandler), func(context.Context, int64, string) (dispatcher, error) { return d, nil })
			}()
			defer func() { stop(); receive(t, joined) }()
			if n := receive(t, starts); n != 4 {
				t.Fatal("unexpected run after restart", n)
			}
		})
	}
}

func TestLiveRetryDoesNotDelayDiscovery(t *testing.T) {
	d, g, task := pollingTask(t)
	d.cfg.Execution.RetryInterval = 10 * time.Second
	d.cfg.Execution.MaxRetries = 2
	d.cfg.CI.Mode = "disabled"
	f := &flakyRevision{gates: g, failures: []error{github.ErrMergeabilityPending, github.ErrMergeabilityPending}}
	d.remote = f
	s := newScheduler(1)
	s.active = 1 // hold capacity while the live loop observes
	now := time.Unix(0, 0)
	s.now = func() time.Time { return now }
	live := newLiveProjectPoll(slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(t.Context())
	defer func() { cancel(); s.cancelPending(d.p.ID) }()
	items := []candidate{{issue: platform.Issue{Number: 42}, tracked: &task}, queuedIssue(43)}
	s.after = func(time.Duration) <-chan time.Time { t.Fatal("inline retry"); return nil }
	pass := func() {
		t.Helper()
		if _, err := live.observe(ctx, s, d, items); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	now = now.Add(5 * time.Second)
	pass()
	claim, err := d.db.Task(ctx, d.p.ID, 43)
	if err != nil || !claim.Pending || f.calls != 1 || len(live.jobs) != 1 {
		t.Fatal(claim, err, f.calls)
	}
	// Advance only the retry timer, never a regular project tick.
	var delays []time.Duration
	s.after = func(delay time.Duration) <-chan time.Time {
		delays = append(delays, delay)
		now = now.Add(delay)
		tick := make(chan time.Time)
		close(tick)
		return tick
	}
	live.wait(ctx, s, d, nil, time.Minute)
	if !slices.Equal(delays, []time.Duration{5 * time.Second, 20 * time.Second, 35 * time.Second}) || f.calls != 3 || len(live.retries) != 0 || recoveryTask(t, d).Phase != "AwaitingMerge" {
		t.Fatal(delays, f.calls, live.retries)
	}
}

func TestLiveRefreshPreservesQueueOrder(t *testing.T) {
	d, g, _ := pollingTask(t)
	g.r.Verdict = ""
	g.ci.State = "pending"
	s := newScheduler(1)
	s.active = 1
	live := newLiveProjectPoll(slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(t.Context())
	defer func() { cancel(); s.cancelPending(d.p.ID) }()
	for n := int64(43); n < 48; n++ {
		task := recoveryTask(t, d)
		items := []candidate{{issue: platform.Issue{Number: 42}, tracked: &task}, queuedIssue(n)}
		if _, err := live.observe(ctx, s, d, items); err != nil {
			t.Fatal(err)
		}
		q := s.projects[d.p.ID]
		if len(q.pending) != int(n-41) || q.pending[0].issue.Number != 42 || q.pending[0].tracked.Version != recoveryTask(t, d).Version {
			t.Fatal("review lost position or retained stale task")
		}
	}
	g.r.Verdict = "APPROVED"
	g.ci.State = "passed"
	task := recoveryTask(t, d)
	if _, err := live.observe(ctx, s, d, []candidate{{issue: platform.Issue{Number: 42}, tracked: &task}}); err != nil {
		t.Fatal(err)
	}
	if live.jobs[42] != nil || s.projects[d.p.ID].pending[0].issue.Number != 43 {
		t.Fatal("superseded review still queued")
	}
}

func TestLiveRefreshPreservesProjectTurn(t *testing.T) {
	a, g, _ := pollingTask(t)
	g.r.Verdict = ""
	g.ci.State = "pending"
	a.cfg.Scheduler.Project = 2
	b := anotherProject(t, a)
	b.source = queueSource{&offlineSource{target: "main", baseline: g.r.BaseSHA}}
	starts := make(chan int64, 3)
	release := make(chan struct{})
	b.start = func(ctx context.Context, task store.Task) (coder, error) {
		starts <- task.Issue
		select {
		case <-ctx.Done():
		case <-release:
		}
		return nil, errors.New("offline")
	}
	ctx, cancel := context.WithCancel(t.Context())
	s := newScheduler(1)
	live := newLiveProjectPoll(slog.New(slog.DiscardHandler))
	jobs := s.submit(ctx, b, []candidate{queuedIssue(1)})
	defer func() {
		cancel()
		s.cancelPending(a.p.ID)
		s.cancelPending(b.p.ID)
		for _, j := range jobs {
			receive(t, j.done)
		}
		for _, j := range live.jobs {
			receive(t, j.done)
		}
	}()
	receive(t, starts)
	refresh := func() {
		t.Helper()
		task, err := a.db.Task(ctx, a.p.ID, 42)
		if err != nil {
			t.Fatal(err)
		}
		items := []candidate{{issue: platform.Issue{Number: 42}, tracked: &task}}
		if _, err := live.observe(ctx, s, a, items); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	jobs = append(jobs, s.submit(ctx, b, []candidate{queuedIssue(2), queuedIssue(3)})...)
	for range 3 {
		refresh()
		s.mu.Lock()
		first := len(s.ready) == 2 && s.ready[0] == s.projects[a.p.ID] && s.ready[1] == s.projects[b.p.ID]
		s.mu.Unlock()
		if !first {
			t.Fatal("refresh moved A behind B's backlog")
		}
	}

	// B can use a slot that opens during a slow refresh. A still gets
	// the next turn once its snapshot is current.
	held := heldRevision{gates: g, entered: make(chan struct{}), release: make(chan struct{})}
	a.remote = held
	task := recoveryTask(t, a)
	finished := make(chan error, 1)
	go func() {
		_, err := live.observe(ctx, s, a, []candidate{{issue: platform.Issue{Number: 42}, tracked: &task}})
		finished <- err
	}()
	released := false
	defer func() {
		if !released {
			cancel()
			_ = receive(t, finished)
		}
	}()
	receive(t, held.entered)
	release <- struct{}{}
	if n := receive(t, starts); n != 2 {
		t.Fatal(n)
	}
	close(held.release)
	err := receive(t, finished)
	released = true
	if err != nil {
		t.Fatal(err)
	}
	a.remote = g
	refresh()
	g.r.Verdict = "APPROVED"
	g.ci.State = "passed"
	release <- struct{}{}
	if n := receive(t, starts); n != 3 || recoveryTask(t, a).Phase != "AwaitingMerge" {
		t.Fatal("A did not revalidate before B's next run", n)
	}
}

func TestLiveDependenciesBeforeAndAfterQueueing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	d := offlineProject(t)
	src := &dependencySource{
		offlineSource: &offlineSource{issue: platform.Issue{Number: 42, ID: 100, Eligible: true}, target: "main", baseline: strings.Repeat("a", 40)},
		links:         map[int64][]int64{42: {41}},
	}
	d.source = src
	d.start = func(context.Context, store.Task) (coder, error) {
		t.Error("launched with unresolved dependency")
		return nil, errors.New("blocked")
	}
	s := newScheduler(1)
	s.active = 1
	d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
	defer func() {
		cancel()
		s.cancelPending(d.p.ID)
		for _, j := range d.live.jobs {
			receive(t, j.done)
		}
	}()
	results, err := s.pass(ctx, d, 42, Resume{})
	if err != nil || len(results) != 1 || results[0].Phase != "Waiting" || len(d.live.jobs) != 0 {
		t.Fatal(results, err)
	}
	src.links = nil
	if _, err = s.pass(ctx, d, 42, Resume{}); err != nil || d.live.jobs[42] == nil {
		t.Fatal("unblocked claim missing", err)
	}
	src.links = map[int64][]int64{42: {40}}
	s.mu.Lock()
	s.active = 0
	s.fill()
	s.mu.Unlock()
	j := d.live.jobs[42]
	receive(t, j.done)
	if j.err != nil || j.result.Phase != "Waiting" || j.result.Reason != "awaiting merge #40" {
		t.Fatal(j.result, j.err)
	}
}

type transientBranchSource struct{ *dependencySource }

func (transientBranchSource) DefaultBranch(context.Context, string) (string, error) {
	return "", platform.ErrTransient
}

func TestLiveDependencyLookupRecovers(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	d := offlineProject(t)
	src := &dependencySource{offlineSource: &offlineSource{issue: platform.Issue{Number: 42, ID: 100, Eligible: true}}, links: map[int64][]int64{42: {41}}}
	d.source = transientBranchSource{src}
	d.cfg.Execution.MaxRetries = 1
	s := newScheduler(1)
	s.active = 1
	now := time.Unix(0, 0)
	s.now = func() time.Time { return now }
	d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
	defer func() { cancel(); s.cancelPending(d.p.ID) }()
	if _, err := s.pass(ctx, d, 42, Resume{}); err != nil || len(d.live.retries) != 1 {
		t.Fatal(err, d.live.retries)
	}
	now = now.Add(d.cfg.Execution.RetryInterval)
	d.source = src
	results, err := s.pass(ctx, d, 42, Resume{})
	if err != nil || len(results) != 1 || results[0].Phase != "Waiting" || results[0].Reason != "awaiting merge #41" || len(d.live.jobs) != 0 {
		t.Fatal(results, err)
	}
	waiting := recoveryTask(t, d)
	src.links = nil
	if _, err := s.pass(ctx, d, 0, Resume{}); err != nil || d.live.jobs[42] == nil || d.live.jobs[42].tracked.ID != waiting.ID {
		t.Fatal("claim failed to recover", err)
	}
}

func TestLiveRetryRestartDuringDiscoveryBackoff(t *testing.T) {
	ctx := t.Context()
	d, g, task := pollingTask(t)
	d.cfg.CI.Mode = "disabled"
	d.cfg.Execution.MaxRetries = 1
	now := time.Unix(1700000000, 0)
	start := now
	scan := &unavailableScan{source: d.source, failure: platform.WithRetryHint(platform.ErrRateLimit, http.Header{"Retry-After": {"90"}}, now)}
	d.source = scan
	remote := &flakyRevision{gates: g, failures: []error{platform.ErrTransient, platform.ErrTransient}}
	d.remote = remote
	startPoll := func() *scheduler {
		d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
		s := newScheduler(1)
		s.active = 1
		s.now = func() time.Time { return now }
		s.after = func(time.Duration) <-chan time.Time { t.Fatal("inline wait"); return nil }
		if _, err := s.pass(ctx, d, 0, Resume{}); err != nil {
			t.Fatal(err)
		}
		if !d.live.discoveryDue.Equal(start.Add(90*time.Second)) || len(d.live.retries) != 1 || remote.calls != 1 || scan.calls != 1 {
			t.Fatal(d.live.discoveryDue, d.live.retries, remote.calls, scan.calls)
		}
		return s
	}
	startPoll()
	d.db = openOfflineStore(t, d.home)
	now = now.Add(10 * time.Second)
	s := startPoll()
	var waits []time.Duration
	s.after = func(delay time.Duration) <-chan time.Time {
		waits = append(waits, delay)
		now = now.Add(delay)
		return time.After(0)
	}
	d.live.wait(ctx, s, d, nil, time.Minute)
	saved := recoveryTask(t, d)
	if !slices.Equal(waits, []time.Duration{20 * time.Second, 40 * time.Second}) || saved.Reason != "retry_exhausted" || saved.RunID != task.RunID || saved.RepairRounds != 0 || remote.calls != 2 || scan.calls != 1 {
		t.Fatal(waits, saved, remote.calls, scan.calls)
	}
}

func TestLiveFetchRetryAtCapacity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	start := d.start
	d.start = transientStart(d)
	now := time.Unix(1800000000, 0)
	d.now = func() time.Time { return now }
	if _, err := d.run(ctx, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	failed := recoveryTask(t, d)
	d.start = start
	c.after = (*offlineCoder).publish
	d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
	s := newScheduler(1)
	s.active = 1 // Another task holds the only execution slot.
	poll := func() {
		t.Helper()
		if _, err := s.pass(ctx, d, 0, Resume{}); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	if len(d.live.jobs) != 0 {
		t.Fatal("queued a fetch during backoff")
	}
	now = time.UnixMilli(failed.FetchDue)
	poll()
	queued := d.live.jobs[42]
	if queued == nil || c.starts != 0 {
		t.Fatal("due retry bypassed capacity")
	}
	poll()
	if d.live.jobs[42] != queued || c.starts != 0 || recoveryTask(t, d).RunID != failed.RunID {
		t.Fatal("due retry bypassed capacity or lost its queue position")
	}
	s.mu.Lock()
	s.active--
	s.fill()
	s.mu.Unlock()
	receive(t, queued.done)
	if queued.err != nil || queued.result.Phase != "Reviewing" || c.starts != 1 || c.turns != 1 || c.writes != 1 {
		t.Fatal(queued.result, queued.err, c.starts, c.turns)
	}
}
