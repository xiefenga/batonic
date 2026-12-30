package daemon

import (
	"context"
	"errors"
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
