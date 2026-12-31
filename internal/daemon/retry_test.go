package daemon

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

func retryLoader(t *testing.T, d dispatcher) projectLoader {
	t.Helper()
	if err := d.db.SetEnabled(t.Context(), d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	return func(context.Context, int64, string) (dispatcher, error) { return d, nil }
}

func TestOnlineRetry(t *testing.T) {
	ctx := t.Context()
	d := offlineProject(t)
	d.source = queueSource{&offlineSource{target: "main", baseline: strings.Repeat("a", 40)}}
	started := make(chan int64, 4)
	release := make(chan struct{})
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		started <- task.Issue
		if task.Issue == 43 {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return nil, errors.New("launch failed")
	}
	s := newScheduler(1)
	if _, err := s.schedule(ctx, d, []candidate{queuedIssue(42)}); err != nil {
		t.Fatal(err)
	}
	if receive(t, started) != 42 {
		t.Fatal("wrong task")
	}
	key := controlKey(t, d, 42, "retry")
	if got := s.requestRetry(ctx, ctx, d.db, key, nil); got.Outcome != "disabled" {
		t.Fatal(got)
	}
	load := retryLoader(t, d)
	lifetime, stop := context.WithCancel(ctx)
	defer stop()
	other := s.submit(lifetime, d, []candidate{queuedIssue(43)})
	if receive(t, started) != 43 {
		t.Fatal("wrong task")
	}
	before := controlKey(t, d, 43, "pause")
	endpoint := ipc.Isolated(rand.Uint64())
	server, err := endpoint.Listen(lifetime)
	if err != nil {
		t.Fatal(err)
	}
	server.SetRetry(d.home, func(request context.Context, c ipc.Control) ipc.RetryResult {
		return s.requestRetry(request, lifetime, d.db, c, load)
	})
	done := make(chan error, 1)
	go func() { done <- server.Serve(lifetime, stop, d.db, 1) }()
	if _, err := endpoint.Retry(ctx, t.TempDir(), key); err == nil {
		t.Fatal("wrong home")
	}
	for _, want := range []string{"accepted", "already queued"} {
		got, err := endpoint.Retry(ctx, d.home, key)
		if err != nil || got.Step != "retry-coding" || got.Outcome != want {
			t.Fatal(got, err)
		}
	}
	if controlKey(t, d, 43, "pause") != before || len(started) != 0 {
		t.Fatal("retry interrupted another task or exceeded capacity")
	}
	close(release)
	if _, err := s.wait(ctx, d.p.ID, other); err != nil {
		t.Fatal(err)
	}
	s.retryWorkers.Wait()
	if receive(t, started) != 42 || len(started) != 0 {
		t.Fatal("unexpected launches")
	}
	if got, err := endpoint.Retry(ctx, d.home, key); err != nil || got.Outcome != "stale" {
		t.Fatal(got, err)
	}
	stop()
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestRetryRestart(t *testing.T) {
	for _, action := range []string{"dispatch", "pause", "cancel", "revoked"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			d := offlineProject(t)
			src := &offlineSource{target: "main", baseline: strings.Repeat("a", 40), issue: queuedIssue(42).issue}
			d.source = src
			starts := 0
			d.start = func(context.Context, store.Task) (coder, error) { starts++; return nil, errors.New("launch failed") }
			if _, err := newScheduler(1).schedule(ctx, d, []candidate{queuedIssue(42)}); err != nil {
				t.Fatal(err)
			}
			key := controlKey(t, d, 42, "retry")
			retryLoader(t, d)
			// Simulate a crash after commit, before submitting the job or replying.
			if _, err := d.db.QueueRetry(ctx, recoveryTask(t, d), "retry-coding"); err != nil {
				t.Fatal(err)
			}
			d.db = openOfflineStore(t, d.home)
			d.policy = func(context.Context, map[string][32]byte) bool { return true }
			load := retryLoader(t, d)
			s := newScheduler(1)
			if got := s.requestRetry(ctx, ctx, d.db, key, load); got.Outcome != "already queued" {
				t.Fatal(got)
			}
			if action == "pause" || action == "cancel" {
				if err := s.control(ctx, d.db, controlKey(t, d, 42, action), load); err != nil {
					t.Fatal(err)
				}
				got := s.requestRetry(ctx, ctx, d.db, controlKey(t, d, 42, "retry"), load)
				if action == "pause" && got.Outcome != "paused" || action == "cancel" && got.Outcome != "cancelled" {
					t.Fatal(got)
				}
			} else {
				src.revoked = action == "revoked"
				_, err := s.pass(ctx, d, 42, Resume{})
				if src.revoked && !errors.Is(err, store.ErrStale) || !src.revoked && err != nil {
					t.Fatal(err)
				}
			}
			if recoveryTask(t, d).RetryStep != "" || action == "dispatch" && starts != 2 || action != "dispatch" && starts != 1 {
				t.Fatal(starts)
			}
		})
	}
}

func TestRetryBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d, g, _ := pollingTask(t)
	d.cfg.Execution.MaxRetries = 1
	d.cfg.CI.Mode = "disabled"
	f := &flakyRevision{gates: g, failures: []error{platform.ErrTransient, platform.ErrTransient}}
	d.remote = f
	load := retryLoader(t, d)
	s := newScheduler(1)
	waiting := make(chan struct{})
	s.after = func(time.Duration) <-chan time.Time { close(waiting); return nil }
	done := make(chan error, 1)
	go func() { _, err := s.pass(ctx, d, 42, Resume{}); done <- err }()
	receive(t, waiting)
	got := s.requestRetry(ctx, ctx, d.db, controlKey(t, d, 42, "retry"), load)
	if got.Step != "check" || got.Outcome != "accepted" {
		t.Fatal(got)
	}
	if err := receive(t, done); err != nil || f.calls != 2 || recoveryTask(t, d).Reason != "retry_exhausted" {
		t.Fatal(err, f.calls)
	}
	got = s.requestRetry(ctx, ctx, d.db, controlKey(t, d, 42, "retry"), load)
	s.retryWorkers.Wait()
	if got.Step != "verify" || recoveryTask(t, d).Phase != "Reviewing" || f.calls != 3 {
		t.Fatal(got, recoveryTask(t, d), f.calls)
	}
}

func TestRetryInterruptedImplementation(t *testing.T) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	c.after = func(*offlineCoder) { cancel() }
	if _, err := d.claim(interrupted, &candidate{issue: c.source.issue}); err != nil {
		t.Fatal(err)
	}
	c.after = (*offlineCoder).publish
	start := d.start
	d.start = func(ctx context.Context, active store.Task) (coder, error) {
		if _, err := start(ctx, active); err != nil {
			return nil, err
		}
		return resumedCoder{c}, nil
	}
	s := newScheduler(1)
	got := s.requestRetry(ctx, ctx, d.db, controlKey(t, d, 42, "retry"), retryLoader(t, d))
	s.retryWorkers.Wait()
	task := recoveryTask(t, d)
	if got.Step != "resume-coding" || task.Phase != "Reviewing" || task.PullRequest != 7 || c.writes != 1 {
		t.Fatal(got, task, c.writes)
	}
}

func TestRetryMissingVerdict(t *testing.T) {
	ctx := t.Context()
	d, _, task := pollingTask(t)
	if _, err := d.db.Transition(ctx, task, "Blocked", "review_missing", "open"); err != nil {
		t.Fatal(err)
	}
	s := newScheduler(1)
	got := s.requestRetry(ctx, ctx, d.db, controlKey(t, d, 42, "retry"), retryLoader(t, d))
	if got.Outcome != "review missing" || got.Step != "" || recoveryTask(t, d).RetryStep != "" {
		t.Fatal(got)
	}
}

func TestLiveRetryBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d, g, task := pollingTask(t)
	d.cfg.Execution.MaxRetries = 2
	d.cfg.Execution.RetryInterval = time.Minute
	d.cfg.CI.Mode = "disabled"
	f := &flakyRevision{gates: g, failures: []error{platform.ErrTransient, platform.ErrTransient}}
	d.remote = f
	load := retryLoader(t, d)
	s := newScheduler(1)
	live := newLiveProjectPoll(slog.New(slog.DiscardHandler))
	if _, err := live.observe(ctx, s, d, []candidate{{issue: queuedIssue(42).issue, tracked: &task}}); err != nil {
		t.Fatal(err)
	}
	waits := make(chan time.Duration, 3)
	s.after = func(delay time.Duration) <-chan time.Time { waits <- delay; return nil }
	done := make(chan struct{})
	go func() { defer close(done); live.wait(ctx, s, d, nil, 10*time.Minute) }()
	key := controlKey(t, d, 42, "retry")
	if delay := receive(t, waits); delay < time.Minute-time.Second {
		t.Fatal(delay)
	}
	if got := s.requestRetry(ctx, ctx, d.db, key, load); got != (ipc.RetryResult{Step: "check", Outcome: "accepted"}) {
		t.Fatal(got)
	}
	if delay := receive(t, waits); delay < 2*time.Minute-time.Second {
		t.Fatal(delay)
	}
	cancel()
	receive(t, done)
	if f.calls != 2 || live.retries[42].attempt != 2 {
		t.Fatal(f.calls, live.retries)
	}

	d = reopenPoll(t, d)
	d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
	d.cfg.Execution.MaxRetries = 4
	f.failures = []error{platform.ErrTransient}
	s = newScheduler(1)
	now := time.Now()
	s.now = func() time.Time { return now }
	restarted := t.Context()
	if _, err := s.pass(restarted, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	if f.calls != 2 || d.live.retries[42].attempt != 2 {
		t.Fatal("restart skipped backoff", f.calls, d.live.retries)
	}
	load = retryLoader(t, d)
	s.after = func(delay time.Duration) <-chan time.Time {
		if len(d.live.retries) != 0 {
			if delay < time.Minute || delay > 2*time.Minute {
				t.Fatal(delay)
			}
			if got := s.requestRetry(restarted, restarted, d.db, key, load); got != (ipc.RetryResult{Step: "check", Outcome: "already queued"}) {
				t.Fatal(got)
			}
		}
		now = now.Add(delay)
		tick := make(chan time.Time)
		close(tick)
		return tick
	}
	d.live.wait(restarted, s, d, nil, 10*time.Minute)
	if f.calls != 3 || recoveryTask(t, d).Reason != "retry_exhausted" {
		t.Fatal(f.calls, recoveryTask(t, d))
	}
}

type transientBlockers struct {
	*offlineSource
	calls int
}

func (s *transientBlockers) Blockers(context.Context, string, int64) ([]platform.Dependency, error) {
	s.calls++
	return nil, platform.ErrTransient
}

func TestRestartRetryUsesCapacityAndDependencyBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := offlineProject(t)
	src := &offlineSource{target: "main", baseline: strings.Repeat("a", 40), issue: queuedIssue(42).issue}
	d.source = src
	d.cfg.Execution.MaxRetries = 2
	d.cfg.Execution.RetryInterval = time.Minute
	starts := 0
	d.start = func(context.Context, store.Task) (coder, error) { starts++; return nil, errors.New("launch failed") }
	if _, err := newScheduler(1).schedule(ctx, d, []candidate{queuedIssue(42)}); err != nil {
		t.Fatal(err)
	}
	original := controlKey(t, d, 42, "retry")
	retryLoader(t, d)
	queued, err := d.db.QueueRetry(ctx, recoveryTask(t, d), "retry-coding")
	if err != nil {
		t.Fatal(err)
	}
	provider := &transientBlockers{offlineSource: src}
	d.source = provider
	current := controlKey(t, d, 42, "retry")
	d.policy = func(context.Context, map[string][32]byte) bool { return true }
	d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
	s := newScheduler(1)
	s.active = 1
	waits := make(chan time.Duration, 4)
	s.after = func(delay time.Duration) <-chan time.Time { waits <- delay; return nil }
	for range 2 {
		if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
			t.Fatal(err)
		}
	}
	j := d.live.jobs[42]
	if j == nil || len(s.projects[d.p.ID].pending) != 1 || recoveryTask(t, d).Version != queued.Version {
		t.Fatal("recovered retry bypassed capacity")
	}
	s.mu.Lock()
	s.active = 0
	s.fill()
	s.mu.Unlock()
	if delay := receive(t, waits); delay != time.Minute {
		t.Fatal(delay)
	}
	load := retryLoader(t, d)
	if got := s.requestRetry(ctx, ctx, d.db, original, load); got != (ipc.RetryResult{Step: "retry-coding", Outcome: "already queued"}) {
		t.Fatal(got)
	}
	if recoveryTask(t, d).Backoff.Advanced {
		t.Fatal("admission replay spent the advance")
	}
	if got := s.requestRetry(ctx, ctx, d.db, current, load); got != (ipc.RetryResult{Step: "check", Outcome: "accepted"}) {
		t.Fatal(got)
	}
	if delay := receive(t, waits); delay != 2*time.Minute {
		t.Fatal(delay)
	}
	cancel()
	receive(t, j.done)

	// Lose the wake reply and restart with a larger configured budget.
	d = reopenPoll(t, d)
	d.cfg.Execution.MaxRetries = 4
	d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
	s = newScheduler(1)
	tick := make(chan time.Time)
	s.after = func(delay time.Duration) <-chan time.Time { waits <- delay; return tick }
	restarted, stop := context.WithCancel(t.Context())
	defer stop()
	if _, err := s.pass(restarted, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	if delay := receive(t, waits); delay < time.Minute || delay > 2*time.Minute {
		t.Fatal(delay)
	}
	if got := s.requestRetry(restarted, restarted, d.db, current, retryLoader(t, d)); got != (ipc.RetryResult{Step: "check", Outcome: "already queued"}) {
		t.Fatal(got)
	}
	close(tick)
	j = d.live.jobs[42]
	receive(t, j.done)
	saved := recoveryTask(t, d)
	if j.err != nil || j.result.Phase != "Waiting" || len(waits) != 0 || provider.calls != 3 || starts != 1 || saved.RetryStep != "" || saved.RunID != queued.RunID {
		t.Fatal(j.err, j.result, provider.calls, starts, saved)
	}
}

type transientBaseline struct {
	*offlineSource
	calls int
}

func (s *transientBaseline) BranchSHA(context.Context, string, string) (string, error) {
	s.calls++
	return "", platform.ErrTransient
}

func TestPendingWorkerBackoffAfterRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := offlineProject(t)
	src := &transientBaseline{offlineSource: &offlineSource{target: "main", issue: queuedIssue(42).issue}}
	d.source = src
	d.cfg.Execution.MaxRetries = 1
	d.cfg.Execution.RetryInterval = time.Minute
	retryLoader(t, d)
	if _, _, err := d.claimTask(ctx, 42); err != nil {
		t.Fatal(err)
	}
	d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
	s := newScheduler(1)
	waits := make(chan time.Duration, 2)
	s.after = func(delay time.Duration) <-chan time.Time { waits <- delay; return nil }
	if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	receive(t, waits)
	cancel()
	receive(t, d.live.jobs[42].done)
	if src.calls != 1 {
		t.Fatal(src.calls)
	}

	// A new poll must not consume the baseline retry by screening again.
	d = reopenPoll(t, d)
	d.cfg.Execution.MaxRetries = 3
	d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
	s = newScheduler(1)
	s.active = 1
	s.after = func(delay time.Duration) <-chan time.Time { waits <- delay; return nil }
	restarted, stop := context.WithCancel(t.Context())
	defer stop()
	if _, err := s.pass(restarted, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	j := d.live.jobs[42]
	if j == nil || len(d.live.retries) != 0 {
		t.Fatal("worker backoff restored as a screening read")
	}
	if delay := receive(t, waits); delay <= 0 || delay > time.Minute {
		t.Fatal(delay)
	}
	key := controlKey(t, d, 42, "retry")
	if got := s.requestRetry(restarted, restarted, d.db, key, retryLoader(t, d)); got != (ipc.RetryResult{Step: "check", Outcome: "accepted"}) {
		t.Fatal(got)
	}
	s.mu.Lock()
	s.active = 0
	s.fill()
	s.mu.Unlock()
	select {
	case <-j.done:
	case <-waits:
		t.Fatal("worker was granted an extra retry")
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not resume")
	}
	saved := recoveryTask(t, d)
	if j.err != nil || src.calls != 2 || saved.Reason != "retry_exhausted" || saved.RunID != 0 {
		t.Fatal(j.err, src.calls, saved)
	}
}

func TestLiveVerifyAfterAdvancedCheck(t *testing.T) {
	ctx := t.Context()
	d, g, task := pollingTask(t)
	d.cfg.Execution.MaxRetries = 1
	d.cfg.Execution.RetryInterval = time.Minute
	d.cfg.CI.Mode = "disabled"
	f := &flakyRevision{gates: g, failures: []error{platform.ErrTransient}}
	d.remote = f
	if _, err := d.db.Transition(ctx, task, "Blocked", "retry_exhausted", "open"); err != nil {
		t.Fatal(err)
	}
	load := retryLoader(t, d)
	s := newScheduler(1)
	d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
	if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	key := controlKey(t, d, 42, "retry")
	stop := make(chan struct{})
	s.after = func(time.Duration) <-chan time.Time {
		if len(d.live.retries) == 0 {
			close(stop)
		} else if got := s.requestRetry(ctx, ctx, d.db, key, load); got != (ipc.RetryResult{Step: "check", Outcome: "accepted"}) {
			t.Fatal(got)
		}
		return nil
	}
	d.live.wait(ctx, s, d, stop, 10*time.Minute)
	d = reopenPoll(t, d)
	s = newScheduler(1)
	load = retryLoader(t, d)
	if got := s.requestRetry(ctx, ctx, d.db, key, load); got.Outcome != "stale" || f.calls != 2 {
		t.Fatal(got, f.calls)
	}
	fresh := controlKey(t, d, 42, "retry")
	got := s.requestRetry(ctx, ctx, d.db, fresh, load)
	s.retryWorkers.Wait()
	if got != (ipc.RetryResult{Step: "verify", Outcome: "accepted"}) || recoveryTask(t, d).Phase != "Reviewing" || f.calls != 3 {
		t.Fatal(got, recoveryTask(t, d), f.calls)
	}
}

func TestOnlineFetchSchedule(t *testing.T) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	d.cfg.Execution.MaxRetries = 2
	d.start = transientStart(d)
	now := time.Unix(1800000000, 0)
	d.now = func() time.Time { return now }
	if _, err := d.run(ctx, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	failed := recoveryTask(t, d)
	if failed.FetchDue <= now.UnixMilli() {
		t.Fatal(failed)
	}
	retry := func() store.Task {
		t.Helper()
		ctx := t.Context()
		key := controlKey(t, d, 42, "retry")
		s := newScheduler(1)
		load := retryLoader(t, d)
		got := s.requestRetry(ctx, ctx, d.db, key, load)
		s.retryWorkers.Wait()
		if got != (ipc.RetryResult{Step: "retry-coding", Outcome: "accepted"}) {
			t.Fatal(got)
		}
		d = reopenPoll(t, d)
		if got := s.requestRetry(ctx, ctx, d.db, key, retryLoader(t, d)); got.Outcome != "stale" {
			t.Fatal(got)
		}
		return recoveryTask(t, d)
	}
	d.source = &dependencySource{offlineSource: c.source, links: map[int64][]int64{42: {41}}}
	if got := retry(); got.RunID != failed.RunID || got.FetchDue != failed.FetchDue || got.FetchAttempt != 0 || got.RetryStep != "" {
		t.Fatal(got)
	}
	d.source = &fetchReadFixture{offlineSource: c.source, issueError: platform.ErrTransient}
	if got := retry(); got.RunID != failed.RunID || got.FetchAttempt != 1 || got.FetchDue != now.Add(2*d.cfg.Execution.RetryInterval).UnixMilli() {
		t.Fatal(got)
	}
	if got := retry(); got.RunID != failed.RunID || got.FetchAttempt != 2 || got.FetchDue != 0 || c.starts != 0 {
		t.Fatal(got)
	}
}
