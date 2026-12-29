package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
)

// Exercise the SQLite claim, prompt, authorization and launch boundary
// without giving a process access to any credentials.
type queueSource struct{ *offlineSource }

func (s queueSource) RecheckIssue(_ context.Context, _ string, n int64, _ []string) (platform.Issue, error) {
	return queuedIssue(n).issue, nil
}
func (queueSource) DiscoverPullRequest(context.Context, string, int64, string, string, string) (*platform.PullRequest, error) {
	return nil, nil
}
func queuedIssue(n int64) candidate {
	return candidate{issue: platform.Issue{Number: n, ID: 100 + n, Title: "Change", Eligible: true}}
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	// The barrier may include a full managed Git checkout on Windows.
	case <-time.After(30 * time.Second):
		t.Fatal("scheduler stalled")
	}
	var zero T
	return zero
}

func TestSchedulerMixedProjects(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a, _ := acceptanceFixture(t, "main")
	a.cfg.Scheduler.Global, a.cfg.Scheduler.Project = 4, 2
	a.source = queueSource{&offlineSource{target: "main", baseline: strings.Repeat("a", 40)}}
	c := anotherProject(t, a)
	b := schedulerLabProject(t, a)
	type launch struct {
		project, issue int64
		release        chan struct{}
	}
	starts := make(chan launch, 10)
	start := func(ctx context.Context, task store.Task) (coder, error) {
		l := launch{task.ProjectID, task.Issue, make(chan struct{})}
		starts <- l
		select {
		case <-l.release:
		case <-ctx.Done():
		}
		return nil, errors.New("offline agent failure")
	}
	a.start, c.start = start, start
	b.lab.launch = func(d dispatcher, ctx context.Context, task store.Task, purpose, path string) (coder, error) {
		if d.lab == b.lab || purpose != "implement" || path != task.Workspace {
			t.Error("incorrect GitLab dispatch")
		}
		return start(ctx, task)
	}
	s := newScheduler(a.cfg.Scheduler.Global)
	batch := []candidate{queuedIssue(1), queuedIssue(2), queuedIssue(3), queuedIssue(3)}
	var jobs []*job
	defer func() {
		cancel()
		for _, j := range jobs {
			receive(t, j.done)
		}
	}()
	for _, d := range []dispatcher{a, b, c} {
		jobs = append(jobs, s.submit(ctx, d, batch)...)
		if len(s.submit(ctx, d, batch)) != 0 {
			t.Fatal("duplicate queued or running task")
		}
	}
	if len(jobs) != 9 {
		t.Fatal(len(jobs))
	}
	groups := map[int64][]launch{}
	for range 4 {
		l := receive(t, starts)
		groups[l.project] = append(groups[l.project], l)
	}
	if len(groups[a.p.ID]) != 2 || len(groups[b.p.ID]) != 2 {
		t.Fatal(groups)
	}
	check := func(active, ready int) {
		t.Helper()
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.active != active || len(s.ready) != ready {
			t.Fatal(s.active, len(s.ready))
		}
		for _, q := range s.projects {
			if q.active > 2 {
				t.Fatal("project limit exceeded")
			}
		}
	}
	check(4, 1)
	// C is already waiting when A frees a slot. Then A gets a turn
	// before C takes its second slot, even as B fails.
	close(groups[a.p.ID][0].release)
	first := receive(t, starts)
	if first.project != c.p.ID || first.issue != 1 {
		t.Fatal(first)
	}
	close(groups[b.p.ID][0].release)
	second := receive(t, starts)
	if second.project != a.p.ID || second.issue != 3 {
		t.Fatal(second)
	}
	check(4, 2)
	for _, l := range []launch{first, second, groups[a.p.ID][1], groups[b.p.ID][1]} {
		close(l.release)
	}
	for range 3 {
		close(receive(t, starts).release)
	}
	for _, j := range jobs {
		receive(t, j.done)
		if j.err != nil || j.result.Reason != store.StartupLaunch {
			t.Fatal(j.result, j.err)
		}
	}
	check(0, 0)
	// A dispatch error in an unregistered project must leave the scheduler
	// available for healthy projects, including a retry of a blocked task.
	broken := a
	broken.p.ID = 999
	if _, err := s.schedule(ctx, broken, batch[:1]); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if res, err := s.schedule(ctx, c, batch[:1]); err != nil || len(res) != 1 || res[0].Phase != "Blocked" {
		t.Fatal(res, err)
	}
	check(0, 0)
}

type stoppingCoder struct {
	coder
	opened, closing, reaped chan struct{}
}

func (c stoppingCoder) Open(ctx context.Context, _ *agent.Reference, _ func(context.Context, agent.Reference) error) (agent.Reference, error) {
	close(c.opened)
	<-ctx.Done()
	return agent.Reference{}, ctx.Err()
}
func (c stoppingCoder) Close() error {
	close(c.closing)
	<-c.reaped
	return nil
}

func TestSchedulerCancellation(t *testing.T) {
	d, _ := acceptanceFixture(t, "main")
	s := newScheduler(1)
	peer := stoppingCoder{nil, make(chan struct{}), make(chan struct{}), make(chan struct{})}
	d.start = func(context.Context, store.Task) (coder, error) { return peer, nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := s.pass(ctx, d, 42, Resume{})
		done <- err
	}()
	receive(t, peer.opened)
	// A queued pass must be cancellable even while the only worker is
	// blocked. Its issue can then be admitted by a later pass.
	waiting, stop := context.WithCancel(t.Context())
	pending := s.submit(waiting, d, []candidate{queuedIssue(43)})
	stop()
	if _, err := s.wait(waiting, d.p.ID, pending); len(pending) != 1 || !errors.Is(err, context.Canceled) {
		t.Fatal("queued cancellation")
	}
	next := s.submit(t.Context(), d, []candidate{{issue: platform.Issue{Number: 43}}})
	cancel()
	receive(t, peer.closing)
	s.mu.Lock()
	held := s.active == 1 && len(s.ready) == 1 && len(next) == 1
	s.mu.Unlock()
	close(peer.reaped)
	if !held || !errors.Is(receive(t, done), context.Canceled) {
		t.Fatal("slot released before reap")
	}
	receive(t, next[0].done)
	if next[0].result.Phase != "Skipped" {
		t.Fatal(next[0].result)
	}
	task, err := d.db.Task(t.Context(), d.p.ID, 42)
	if err != nil || task.Reason != "interrupted" {
		t.Fatal(task, err)
	}
}

func TestSchedulerWaiting(t *testing.T) {
	d, g, task := gatedTask(t)
	s := newScheduler(1)
	for _, state := range []string{"pending", "passed"} {
		g.ci.State = state
		res, err := s.pass(t.Context(), d, 42, Resume{})
		if err != nil || len(res) != 1 {
			t.Fatal(res, err)
		}
		want := "Reviewing"
		if state == "passed" {
			want = "AwaitingMerge"
		}
		if res[0].Phase != want || s.active != 0 || len(s.projects) != 0 {
			t.Fatal(res)
		}
	}
	if _, err := s.schedule(t.Context(), d, []candidate{{issue: platform.Issue{Number: 42}, tracked: &task}}); !errors.Is(err, store.ErrStale) {
		t.Fatal("stale snapshot admitted", err)
	}
}

func anotherProject(t *testing.T, a dispatcher) dispatcher {
	t.Helper()
	p, err := a.db.Find(t.Context(), a.p.Path)
	if err != nil {
		t.Fatal(err)
	}
	p.ID, p.RepositoryID, p.Path, p.Repository = 0, 2, t.TempDir(), "org/another"
	p.ID, err = a.db.Register(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	c := a
	c.p = githubProject(p)
	return c
}

type failedCleanup struct{ coder }

func (failedCleanup) Open(context.Context, *agent.Reference, func(context.Context, agent.Reference) error) (agent.Reference, error) {
	return agent.Reference{}, errors.New("offline session failure")
}
func (failedCleanup) Close() error { return errors.New("tree still running") }

func TestSchedulerUnconfirmedTermination(t *testing.T) {
	for _, purpose := range []string{"implement", "review"} {
		t.Run(purpose, func(t *testing.T) {
			var d dispatcher
			var first candidate
			if purpose == "review" {
				d, _ = reviewFixture(t)
				task, err := d.db.Task(t.Context(), d.p.ID, 42)
				if err != nil {
					t.Fatal(err)
				}
				first = candidate{issue: platform.Issue{Number: 42}, tracked: &task}
			} else {
				var c *offlineCoder
				d, c = acceptanceFixture(t, "main")
				first = candidate{issue: c.source.issue}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d.start = func(context.Context, store.Task) (coder, error) { cancel(); return failedCleanup{}, nil }
			d.follow = func(context.Context, store.Task, string, string) (coder, error) { return failedCleanup{}, nil }
			s := newScheduler(1)
			jobs := s.submit(ctx, d, []candidate{first, queuedIssue(43)})
			for _, j := range jobs {
				receive(t, j.done)
			}
			if jobs[0].result.Reason != terminationUnconfirmed || jobs[0].result.InterruptedRun != 0 || !errors.Is(jobs[1].err, agent.ErrTerminationUnconfirmed) {
				t.Fatal(jobs[0].result, jobs[0].err, jobs[1].err)
			}
			saved, err := d.db.Task(t.Context(), d.p.ID, 42)
			if err != nil || saved.Phase != "Blocked" || saved.Reason != terminationUnconfirmed {
				t.Fatal(saved, err)
			}
			if _, err := s.pass(t.Context(), d, 42, Resume{Run: saved.RunID, SHA: saved.BaselineSHA, Coding: purpose == "implement"}); !errors.Is(err, agent.ErrTerminationUnconfirmed) {
				t.Fatal(err)
			}
			if res, err := s.pass(t.Context(), d, 42, Resume{}); err != nil || len(res) != 1 || res[0].Reason != terminationUnconfirmed {
				t.Fatal("quarantined observation", res, err)
			}
			if s.active != 1 || s.projects[d.p.ID].active != 1 || !s.projects[d.p.ID].seen[42] {
				t.Fatal("lost quarantine")
			}
		})
	}
}

func TestSchedulerCIBackoff(t *testing.T) {
	d, g, task := gatedTask(t)
	g.ci.State = "infrastructure"
	d.cfg.Execution.MaxRetries = 1
	s := newScheduler(1)
	waiting := make(chan struct{})
	retry := make(chan time.Time)
	s.after = func(delay time.Duration) <-chan time.Time {
		if delay != d.cfg.Execution.RetryInterval {
			t.Error(delay)
		}
		close(waiting)
		return retry
	}
	other := anotherProject(t, d)
	other.source = queueSource{&offlineSource{target: "main", baseline: task.BaselineSHA}}
	started := make(chan struct{})
	release := make(chan struct{})
	other.start = func(ctx context.Context, _ store.Task) (coder, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, errors.New("offline launch")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	items := []candidate{{issue: platform.Issue{Number: 42}, tracked: &task}}
	jobs := s.submit(ctx, d, items)
	defer func() {
		cancel()
		for _, j := range jobs {
			receive(t, j.done)
		}
	}()
	receive(t, waiting)
	if len(s.submit(ctx, d, items)) != 0 {
		t.Fatal("lost task reservation during retry")
	}
	jobs = append(jobs, s.submit(ctx, other, []candidate{queuedIssue(42)})...)
	receive(t, started)
	if _, err := d.db.SetControls(ctx, task, true, false); err != nil {
		t.Fatal(err)
	}
	close(retry)
	close(release)
	for _, j := range jobs {
		receive(t, j.done)
	}
	if !errors.Is(jobs[0].err, store.ErrStale) || g.calls != 1 || jobs[1].result.Reason != store.StartupLaunch {
		t.Fatal(jobs[0].err, g.calls, jobs[1].result)
	}
}

func TestSchedulerSharedWorkspace(t *testing.T) {
	d, _ := acceptanceFixture(t, "main")
	remote, sha := offlineRemote(t, "main")
	d.source = queueSource{&offlineSource{baseline: sha, target: "main"}}
	fetching := make(chan struct{}, 2)
	release := make(chan struct{})
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		_, err := d.workspaceEnv(ctx, task, "implement", task.Workspace, nil, func(dir, ref string) error {
			fetching <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			fixtureGit(ctx, t, dir, "fetch", "--no-tags", "--no-write-fetch-head", remote, "refs/heads/main:"+ref)
			return nil
		})
		if err != nil {
			return nil, err
		}
		return nil, errors.New("stop after workspace preparation")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := newScheduler(2)
	jobs := s.submit(ctx, d, []candidate{queuedIssue(42), queuedIssue(43)})
	defer func() {
		cancel()
		for _, j := range jobs {
			receive(t, j.done)
		}
	}()
	for range 2 {
		receive(t, fetching)
	}
	close(release)
	for _, j := range jobs {
		receive(t, j.done)
		if j.err != nil || j.result.Reason != store.StartupLaunch {
			t.Fatal(j.result, j.err)
		}
	}
	for _, j := range jobs {
		if _, err := d.tree(j.issue.Number).Inspect(ctx, sha); err != nil {
			t.Fatal(err)
		}
	}
}

// Complete a real review turn and leave both clean trees at the PR head.
// Only shutdown fails. A later pass has the database but no process handle.
func unreapedReview(t *testing.T) (dispatcher, *offlineTracking, store.Task) {
	t.Helper()
	d, r := reviewFixture(t)
	d.cfg.Scheduler.Global = 1
	d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
		peer := &offlineFollowup{offlineTracking: r, run: run, ref: agent.Reference{Agent: run.Agent, Role: agent.Reviewer, Workspace: path, ID: "review-A"}}
		return unreapedPeer{peer}, nil
	}
	if got := reviewPass(t, d, "Blocked"); got.Reason != terminationUnconfirmed {
		t.Fatal(got)
	}
	task, err := d.db.Task(t.Context(), d.p.ID, 42)
	if err != nil || task.Turns != 1 || task.ReviewSHA != task.HeadSHA || task.Workspace == task.RunWorkspace {
		t.Fatal(task, err)
	}
	return d, r, task
}

type unreapedPeer struct{ coder }

func (unreapedPeer) Close() error { return agent.ErrTerminationUnconfirmed }

func TestSchedulerReplayedBlock(t *testing.T) {
	d, _, task := unreapedReview(t)
	ctx := t.Context()
	if _, err := d.run(ctx, 42, Resume{Run: task.RunID, SHA: task.HeadSHA}); !errors.Is(err, store.ErrStale) {
		t.Fatal("resumed unconfirmed run", err)
	}
	d.source = queueSource{&offlineSource{issue: queuedIssue(43).issue, baseline: task.BaselineSHA, target: "main"}}
	var started int64
	d.start = func(_ context.Context, run store.Task) (coder, error) {
		started = run.Issue
		return nil, errors.New("stop at launch")
	}
	results, err := d.run(ctx, 0, Resume{})
	if err != nil || len(results) != 2 || results[0].Issue != 42 || results[0].Reason != terminationUnconfirmed || results[1].Issue != 43 || started != 43 {
		t.Fatal(results, started, err)
	}
}

func schedulerLabProject(t *testing.T, a dispatcher) dispatcher {
	t.Helper()
	ctx := t.Context()
	lab := store.GitLabProject{Path: t.TempDir(), Version: "test", ProjectID: 41, OwnerID: 1, AuthorName: "Alex", AuthorEmail: "alex@example.org",
		Project:  gitlab.Project{Host: "https://gitlab.example.org", Repository: "team/sub/demo", Owner: "alex"},
		Coder:    gitlab.Bot{ID: 2, Username: "project_41_bot_2", Name: "alex Batonic Coder", Email: "bot2@example.org"},
		Reviewer: gitlab.Bot{ID: 3, Username: "project_41_bot_3", Name: "alex Batonic Reviewer", Email: "bot3@example.org"}}
	var err error
	lab.ID, err = a.db.RegisterGitLab(ctx, lab, "")
	if err != nil {
		t.Fatal(err)
	}
	b := a
	b.lab = &gitLabSource{project: lab, db: a.db}
	b.p = project{ID: lab.ID, RepositoryID: lab.ProjectID, Host: lab.Host, Repository: lab.Repository, CoderID: lab.Coder.ID, ReviewerID: lab.Reviewer.ID}
	b.p.Path = lab.Path
	return b
}
