package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
)

func onlineRequest(t *testing.T, s *scheduler, d dispatcher, key ipc.Control, step string, queued bool) {
	t.Helper()
	r, err := s.requestRetry(t.Context(), d.db, key, func(context.Context, int64, string) (dispatcher, error) { return d, nil })
	if step == "" {
		if !errors.Is(err, store.ErrStale) {
			t.Fatal(r, err)
		}
		return
	}
	if err != nil || r.Step != step || r.Queued != queued {
		t.Fatal(r, err, key, step, queued)
	}
}

func enableRetry(t *testing.T, d dispatcher) ipc.Control {
	t.Helper()
	if err := d.db.SetEnabled(t.Context(), d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	return controlKey(t, d, 42, "retry")
}

func TestOnlineAdmission(t *testing.T) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	d.start = func(context.Context, store.Task) (coder, error) { return nil, errors.New("launch") }
	if _, err := d.run(ctx, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	key := controlKey(t, d, 42, "retry")
	s := newScheduler(1)
	onlineRequest(t, s, d, key, "", false)
	enableRetry(t, d)
	load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
	preview, err := s.retryAdmission(ctx, d.db, key, load, true)
	if err != nil || preview.Step != "retry-coding" || preview.Queued || controlKey(t, d, 42, "retry") != key {
		t.Fatal("probe changed admission", preview, err)
	}
	onlineRequest(t, s, d, key, "retry-coding", false)
	d.db = openOfflineStore(t, d.home)
	s = newScheduler(1)
	onlineRequest(t, s, d, key, "retry-coding", true)
	current := controlKey(t, d, 42, "retry")
	d.source = &dependencySource{offlineSource: c.source, failure: platform.ErrTransient}
	held := make(chan time.Duration, 2)
	s.after = func(delay time.Duration) <-chan time.Time { held <- delay; return nil }
	d.live = newLiveProjectPoll(slog.Default())
	worker, stop := context.WithCancel(ctx)
	defer stop()
	if _, err := s.pass(worker, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	receive(t, held)
	onlineRequest(t, s, d, key, "retry-coding", true)
	preview, err = s.retryAdmission(ctx, d.db, current, load, true)
	if err != nil || preview.Step != "check" || preview.Queued {
		t.Fatal("unexpected check probe", preview, err)
	}
	onlineRequest(t, s, d, current, "check", false)
	receive(t, held)
	stop()
	receive(t, d.live.jobs[42].done)
	d.db = openOfflineStore(t, d.home)
	s = newScheduler(1)
	onlineRequest(t, s, d, current, "check", true)
	task := recoveryTask(t, d)
	saved, err := d.db.ReadRetry(ctx, taskRetry(task))
	if err != nil || saved.Attempt != 2 || !saved.Worker || !saved.Advanced || saved.Limit != d.cfg.Execution.MaxRetries {
		t.Fatal(saved, err)
	}
	paused, err := d.db.SetControls(ctx, task, true, false)
	if err != nil || paused.RetryStep != "" {
		t.Fatal(paused, err)
	}
	onlineRequest(t, s, d, current, "", false)
	onlineRequest(t, s, d, controlKey(t, d, 42, "retry"), "", false)
	if _, err = d.db.SetControls(ctx, paused, false, true); err != nil {
		t.Fatal(err)
	}
	onlineRequest(t, s, d, controlKey(t, d, 42, "retry"), "", false)
}

type failedBaseline struct {
	*offlineSource
	calls int
}

func (f *failedBaseline) BranchSHA(context.Context, string, string) (string, error) {
	f.calls++
	return "", platform.ErrTransient
}

func TestOnlineWorkerRestart(t *testing.T) {
	d, c := acceptanceFixture(t, "main")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &failedBaseline{offlineSource: c.source}
	d.source = f
	d.cfg.Execution.MaxRetries = 1
	s := newScheduler(1)
	s.after = func(time.Duration) <-chan time.Time { cancel(); return nil }
	if _, err := s.pass(ctx, d, 42, Resume{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	d.db = openOfflineStore(t, d.home)
	s = newScheduler(1)
	d.cfg.Execution.MaxRetries = 4
	d.live = newLiveProjectPoll(slog.Default())
	key := enableRetry(t, d)
	onlineRequest(t, s, d, key, "check", false)
	if _, err := s.pass(t.Context(), d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	receive(t, d.live.jobs[42].done)
	if f.calls != 2 || recoveryTask(t, d).Reason != "retry_exhausted" {
		t.Fatal(f.calls, recoveryTask(t, d))
	}
}

func TestOnlineVerifyAfterCheck(t *testing.T) {
	ctx := t.Context()
	d, g, task := pollingTask(t)
	if _, err := d.db.Transition(ctx, task, "Blocked", "retry_exhausted", ""); err != nil {
		t.Fatal(err)
	}
	d.remote = &flakyRevision{gates: g, failures: []error{platform.ErrTransient}}
	d.live = newLiveProjectPoll(slog.Default())
	s := newScheduler(1)
	key := enableRetry(t, d)
	if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	onlineRequest(t, s, d, key, "check", false)
	if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	d.db = openOfflineStore(t, d.home)
	s = newScheduler(1)
	onlineRequest(t, s, d, key, "", false)
	onlineRequest(t, s, d, controlKey(t, d, 42, "retry"), "verify", false)
	if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	receive(t, d.live.jobs[42].done)
	if saved := recoveryTask(t, d); saved.Phase != "Reviewing" || saved.RunID != task.RunID {
		t.Fatal(saved, d.live.jobs[42].err)
	}
}

func TestOnlineFetch(t *testing.T) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	d.cfg.Execution.MaxRetries = 2
	d.start = transientStart(d)
	if _, err := d.run(ctx, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	failed := recoveryTask(t, d)
	d.source = &dependencySource{offlineSource: c.source, links: map[int64][]int64{42: {41}}}
	for attempt := 0; attempt <= 2; attempt++ {
		s := newScheduler(1)
		key := enableRetry(t, d)
		onlineRequest(t, s, d, key, "fetch", false)
		if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
			t.Fatal(err)
		}
		d.db = openOfflineStore(t, d.home)
		onlineRequest(t, newScheduler(1), d, key, "", false)
		got := recoveryTask(t, d)
		if got.RunID != failed.RunID || got.FetchAttempt != attempt || attempt == 0 && got.FetchDue != failed.FetchDue || attempt == 2 && got.FetchDue != 0 {
			t.Fatal(got)
		}
		d.source = &fetchReadFixture{offlineSource: c.source, issueError: platform.ErrTransient}
	}
	onlineRequest(t, newScheduler(1), d, controlKey(t, d, 42, "retry"), "", false)
}

func TestOnlineIPCAtCapacity(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d, c := acceptanceFixture(t, "main")
	d.source = independentSource{&dependencySource{offlineSource: c.source}}
	d.start = func(context.Context, store.Task) (coder, error) { return nil, errors.New("launch") }
	if _, err := d.run(ctx, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	key := enableRetry(t, d)
	started := make(chan int64, 3)
	release := make(chan struct{})
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		started <- task.Issue
		select {
		case <-ctx.Done():
		case <-release:
		}
		return nil, errors.New("launch")
	}
	s := newScheduler(1)
	load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
	endpoint := ipc.Isolated(rand.Uint64())
	server, err := endpoint.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server.SetRetry(d.home, func(ctx context.Context, c ipc.Control) (ipc.RetryResult, error) {
		return s.requestRetry(ctx, d.db, c, load)
	})
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, cancel, d.db, 1) }()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		s.pollProject(ctx, d.p.ID, d.p.Path, time.Hour, slog.New(slog.DiscardHandler), load)
	}()
	defer func() {
		cancel()
		receive(t, stopped)
		if err := receive(t, done); err != nil {
			t.Error(err)
		}
	}()
	if n := receive(t, started); n != 43 {
		t.Fatal(n)
	}
	other := controlKey(t, d, 43, "pause")
	if _, err := endpoint.Retry(ctx, "other", key); !errors.Is(err, ipc.ErrRefused) {
		t.Fatal(err)
	}
	replies := make(chan ipc.RetryResult, 2)
	for range 2 {
		go func() {
			r, e := endpoint.Retry(ctx, d.home, key)
			if e != nil {
				t.Error(e)
			}
			replies <- r
		}()
	}
	a, b := receive(t, replies), receive(t, replies)
	if a.Step != "retry-coding" || b.Step != a.Step || a.Queued == b.Queued || len(started) != 0 || controlKey(t, d, 43, "pause") != other {
		t.Fatal(a, b)
	}
	close(release)
	if n := receive(t, started); n != 42 {
		t.Fatal(n)
	}
	if _, err := endpoint.Retry(ctx, d.home, key); !errors.Is(err, ipc.ErrRefused) {
		t.Fatal(err)
	}
}

func TestOnlineInterruptedPublication(t *testing.T) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	src := &publicationSource{offlineSource: c.source, err: platform.ErrBranchMissing}
	d.source = src
	seedUnpublished(t, d, c)
	task := recoveryTask(t, d)
	r := Resume{Coding: true, Run: task.RunID, Version: task.Version, Branch: task.Branch, SHA: task.HeadSHA}
	d.start = func(_ context.Context, active store.Task) (coder, error) {
		if active.SessionID != task.SessionID || active.HeadSHA != task.HeadSHA || active.Branch != task.Branch {
			t.Error(active)
		}
		c.starts++
		c.task = active
		return resumedCoder{c}, nil
	}
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	c.after = func(*offlineCoder) { cancel() }
	_, _ = d.resumePublication(interrupted, task, r)
	d = reopenPoll(t, d)
	if stopped := recoveryTask(t, d); stopped.Reason != "interrupted" || stopped.Turns != 1 {
		t.Fatal(stopped)
	}
	c.after = func(*offlineCoder) {
		src.pr = &platform.PullRequest{Number: 7, Branch: r.Branch, Target: "main", HeadSHA: r.SHA}
	}
	s := newScheduler(1)
	onlineRequest(t, s, d, enableRetry(t, d), "resume-publication", false)
	if out, err := s.pass(ctx, d, 42, Resume{}); err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || c.starts != 2 {
		t.Fatal(out, err, c.starts)
	}
}

func TestOnlineDueCheckReplay(t *testing.T) {
	ctx := t.Context()
	d, g, task := pollingTask(t)
	blocked, err := d.db.Transition(ctx, task, "Blocked", "retry_exhausted", "")
	if err != nil {
		t.Fatal(err)
	}
	key := enableRetry(t, d)
	s := newScheduler(1)
	now := time.Unix(1800000000, 0)
	s.now = func() time.Time { return now }
	saved, _, err := s.plan(ctx, d, taskRetry(blocked), 0, retryRead{"revision", platform.ErrTransient})
	if err != nil {
		t.Fatal(err)
	}
	now = saved.Due
	held := heldRevision{g, make(chan struct{}), make(chan struct{})}
	d.remote = held
	d.live = newLiveProjectPoll(slog.Default())
	done := make(chan error, 1)
	go func() { _, e := s.pass(ctx, d, 42, Resume{}); done <- e }()
	receive(t, held.entered)
	onlineRequest(t, s, d, key, "check", true)
	close(held.release)
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
	d = reopenPoll(t, d)
	onlineRequest(t, newScheduler(1), d, key, "", false)
	onlineRequest(t, newScheduler(1), d, controlKey(t, d, 42, "retry"), "verify", false)
}

func TestOnlineProviderDeadline(t *testing.T) {
	for _, fetch := range []bool{false, true} {
		t.Run(fmt.Sprintf("fetch=%t", fetch), func(t *testing.T) {
			ctx := t.Context()
			now := time.Unix(1800000000, 123456)
			hint := func(err error) error { return platform.WithRetryHint(err, http.Header{"Retry-After": {"10"}}, now) }
			d, c := acceptanceFixture(t, "main")
			d.now = func() time.Time { return now }
			s := newScheduler(1)
			s.now = d.now
			step := "check"
			if fetch {
				step = "fetch"
				d.start = transientStart(d)
				if _, err := d.run(ctx, 42, Resume{}); err != nil {
					t.Fatal(err)
				}
				now = time.UnixMilli(recoveryTask(t, d).FetchDue)
				d.source = &fetchReadFixture{offlineSource: c.source, issueError: hint(platform.ErrRateLimit)}
				if _, err := d.run(ctx, 42, Resume{}); err != nil {
					t.Fatal(err)
				}
			} else {
				task, _, err := d.claimTask(ctx, 42)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := s.plan(ctx, d, taskRetry(task), 0, retryRead{"trigger", hint(platform.ErrTransient)}); err != nil {
					t.Fatal(err)
				}
			}
			d = reopenPoll(t, d)
			key := enableRetry(t, d)
			s = newScheduler(1)
			s.now = d.now
			now = now.Add(10*time.Second - time.Nanosecond)
			onlineRequest(t, s, d, key, "", false)
			now = now.Add(time.Nanosecond)
			onlineRequest(t, s, d, key, step, false)
		})
	}
}

func TestOnlineVerificationBackoff(t *testing.T) {
	ctx := t.Context()
	d, g, task := pollingTask(t)
	if _, err := d.db.Transition(ctx, task, "Blocked", "retry_exhausted", ""); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1800000000, 0)
	d.cfg.Execution.MaxRetries = 2
	s := newScheduler(1)
	s.now = func() time.Time { return now }
	onlineRequest(t, s, d, enableRetry(t, d), "verify", false)
	limited := platform.WithRetryHint(platform.ErrRateLimit, http.Header{"Retry-After": {"120"}}, now)
	d.remote = &flakyRevision{gates: g, failures: []error{limited}}
	src := &fetchReadFixture{offlineSource: d.source.(*offlineSource), issueError: platform.ErrTransient}
	d.source = src
	var delays []time.Duration
	s.after = func(delay time.Duration) <-chan time.Time {
		delays = append(delays, delay)
		now = now.Add(delay)
		if len(delays) == 2 {
			src.issueError = nil
		}
		ch := make(chan time.Time)
		close(ch)
		return ch
	}
	out, err := s.pass(ctx, d, 42, Resume{})
	if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || !slices.Equal(delays, []time.Duration{120 * time.Second, 2 * d.cfg.Execution.RetryInterval}) {
		t.Fatal(out, err, delays)
	}
}

func TestOnlineVerificationDenied(t *testing.T) {
	ctx := t.Context()
	d, _, task := pollingTask(t)
	if _, err := d.db.Transition(ctx, task, "Blocked", "retry_exhausted", ""); err != nil {
		t.Fatal(err)
	}
	s := newScheduler(1)
	onlineRequest(t, s, d, enableRetry(t, d), "verify", false)
	d.source.(*offlineSource).revoked = true
	if _, err := s.pass(ctx, d, 42, Resume{}); !errors.Is(err, store.ErrStale) {
		t.Fatal(err)
	}
	if got := recoveryTask(t, d); got.Phase != "Blocked" || got.RetryStep != "" || got.RunID != task.RunID {
		t.Fatal(got)
	}
}

func TestOnlineVerificationPolicyReload(t *testing.T) {
	ctx := t.Context()
	d, g, task := pollingTask(t)
	if _, err := d.db.Transition(ctx, task, "Blocked", "retry_exhausted", ""); err != nil {
		t.Fatal(err)
	}
	d.cfg.Execution.MaxRetries = 2
	d.observations = &observationPolicy{expired: make(chan struct{})}
	now := time.Unix(1800000000, 0)
	s := newScheduler(1)
	s.now = func() time.Time { return now }
	onlineRequest(t, s, d, enableRetry(t, d), "verify", false)
	limited := platform.WithRetryHint(platform.ErrRateLimit, http.Header{"Retry-After": {"120"}}, now)
	remote := &flakyRevision{gates: g, failures: []error{limited, github.ErrMergeabilityPending, github.ErrMergeabilityPending}}
	d.remote = remote
	s.after = func(time.Duration) <-chan time.Time { close(d.observations.expired); return nil }
	if _, err := s.pass(ctx, d, 42, Resume{}); !errors.Is(err, store.ErrStale) {
		t.Fatal(err)
	}
	saved, err := d.db.ReadRetry(ctx, taskRetry(recoveryTask(t, d)))
	if err != nil || saved.Attempt != 1 || saved.ProviderUntil != now.Add(120*time.Second).UnixNano() {
		t.Fatal(saved, err)
	}
	d.cfg.CI.Timeout += time.Minute
	d.observations = &observationPolicy{expired: make(chan struct{})}
	var delays []time.Duration
	s.after = func(delay time.Duration) <-chan time.Time {
		s.mu.Lock()
		if s.active != 0 || remote.calls != len(delays)+1 {
			t.Errorf("active=%d reads=%d waits=%d", s.active, remote.calls, len(delays))
		}
		s.mu.Unlock()
		delays = append(delays, delay)
		now = now.Add(delay)
		ch := make(chan time.Time)
		close(ch)
		return ch
	}
	_, err = s.pass(ctx, d, 42, Resume{})
	if !errors.Is(err, store.ErrStale) || remote.calls != 3 || !slices.Equal(delays, []time.Duration{120 * time.Second, 2 * d.cfg.Execution.RetryInterval}) {
		t.Fatal(err, remote.calls, delays)
	}
	if got := recoveryTask(t, d); got.Phase != "Blocked" || got.RetryStep != "" {
		t.Fatal(got)
	}
}

func TestOnlineVerificationClosedWhilePending(t *testing.T) {
	d, g, task := pollingTask(t)
	if _, err := d.db.Transition(t.Context(), task, "Blocked", "retry_exhausted", ""); err != nil {
		t.Fatal(err)
	}
	s := newScheduler(1)
	onlineRequest(t, s, d, enableRetry(t, d), "verify", false)
	remote := &reopeningPull{gates: g}
	d.remote = remote
	if _, err := s.pass(t.Context(), d, 42, Resume{}); !errors.Is(err, store.ErrStale) || remote.reads != 1 {
		t.Fatal(err, remote.reads)
	}
}
