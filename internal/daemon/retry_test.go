package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

func TestRetryRestart(t *testing.T) {
	d, g, task := pollingTask(t)
	d.cfg.CI.Mode = "disabled"
	now := time.Unix(1700000000, 0)
	limited := platform.WithRetryHint(platform.ErrRateLimit, http.Header{"Retry-After": {"45"}}, now)
	f := &flakyRevision{gates: g, failures: []error{errors.Join(limited, errors.New("secret")), platform.ErrTransient, platform.ErrTransient, platform.ErrTransient}}
	d.remote = f
	s := newScheduler(1)
	s.now = func() time.Time { return now }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.after = func(delay time.Duration) <-chan time.Time {
		if delay != 45*time.Second {
			t.Error(delay)
		}
		cancel()
		return nil
	}
	if _, err := s.pass(ctx, d, 42, Resume{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	d.db = openOfflineStore(t, d.home)
	saved, err := d.db.ReadRetry(t.Context(), taskRetry(task))
	if err != nil || saved.Stage != "revision" || saved.Reason != "rate_limit" || saved.Attempt != 1 || !saved.Due.Equal(now.Add(45*time.Second)) {
		t.Fatal(saved, err)
	}
	now = now.Add(15 * time.Second)
	s = newScheduler(1)
	s.now = func() time.Time { return now }
	var waits []time.Duration
	s.after = func(delay time.Duration) <-chan time.Time {
		waits = append(waits, delay)
		now = now.Add(delay)
		ch := make(chan time.Time)
		close(ch)
		return ch
	}
	results, err := s.pass(t.Context(), d, 42, Resume{})
	if err != nil || len(results) != 1 || results[0].Reason != "retry_exhausted" || results[0].Rounds != 0 || f.calls != 4 || !slices.Equal(waits, []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}) {
		t.Fatal(results, err, waits, f.calls)
	}
	if r, err := d.db.ReadRetry(t.Context(), taskRetry(task)); err != nil || r.Stage != "" {
		t.Fatal(r, err)
	}
	f.failures = []error{platform.ErrTransient}
	if _, err := s.pass(t.Context(), d, 42, Resume{}); err != nil || len(waits) != 3 {
		t.Fatal(err, waits)
	}
}

type unavailableScan struct {
	source
	calls   int
	failure error
}

func (u *unavailableScan) PollIssues(context.Context, string, []string) ([]platform.Issue, error) {
	u.calls++
	return nil, u.failure
}

func TestDiscoveryBudget(t *testing.T) {
	for _, limit := range []int{0, 3} {
		d := offlineProject(t)
		d.cfg.Execution.MaxRetries = limit
		src := &unavailableScan{failure: platform.ErrTransient}
		d.source = src
		now := time.Unix(1700000000, 0)
		var waits []time.Duration
		for pass := range 4 {
			s := newScheduler(1)
			s.now = func() time.Time { return now }
			s.after = func(delay time.Duration) <-chan time.Time {
				waits = append(waits, delay)
				now = now.Add(delay)
				ch := make(chan time.Time)
				close(ch)
				return ch
			}
			src.failure = platform.ErrTransient
			if pass == 2 {
				src.failure = nil
			}
			_, err := s.pass(t.Context(), d, 0, Resume{})
			if !errors.Is(err, src.failure) {
				t.Fatal(pass, err)
			}
		}
		expected := []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}[:limit]
		if src.calls != 4+2*limit || !slices.Equal(waits, append(slices.Clone(expected), expected...)) {
			t.Fatal(src.calls, waits)
		}
	}
}

func TestRetryInvalidatedByControl(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		d, _, task := pollingTask(t)
		ctx := t.Context()
		r := taskRetry(task)
		r.Stage, r.Reason, r.Attempt, r.Due = "ci", "ci_infrastructure", 1, time.Now()
		if err := d.db.SaveRetry(ctx, r); err != nil {
			t.Fatal(err)
		}
		if _, err := d.db.SetControls(ctx, task, !cancel, cancel); err != nil {
			t.Fatal(err)
		}
		if err := d.db.SaveRetry(ctx, r); !errors.Is(err, store.ErrStale) {
			t.Fatal(err)
		}
		if got, err := d.db.ReadRetry(ctx, r); err != nil || got.Stage != "" {
			t.Fatal(got, err)
		}
	}
}

func TestDiscoveryBackoffAdmitsTrackedIssue(t *testing.T) {
	d, g, _ := pollingTask(t)
	g.ci.State = "passed"
	d.source = &unavailableScan{source: d.source, failure: platform.ErrTransient}
	d.cfg.Execution.MaxRetries = 1
	s := newScheduler(1)
	s.after = func(time.Duration) <-chan time.Time {
		// Admission must precede the wait, even if the job already finished.
		s.mu.Lock()
		q := s.projects[d.p.ID]
		admitted := q != nil && q.stops[42] != nil
		s.mu.Unlock()
		if !admitted && recoveryTask(t, d).Phase != "AwaitingMerge" {
			t.Error("tracked task stranded")
		}
		ch := make(chan time.Time)
		close(ch)
		return ch
	}
	results, err := s.pass(t.Context(), d, 0, Resume{})
	if !errors.Is(err, platform.ErrTransient) || len(results) != 1 || results[0].Phase != "AwaitingMerge" || g.calls != 1 {
		t.Fatal(results, err, g.calls)
	}
}

func TestRetryRechecksAuthorization(t *testing.T) {
	d, g, task := pollingTask(t)
	d.remote = &flakyRevision{gates: g, failures: []error{platform.ErrTransient}}
	s := newScheduler(1)
	s.after = func(time.Duration) <-chan time.Time {
		d.source.(*offlineSource).revoked = true
		ch := make(chan time.Time)
		close(ch)
		return ch
	}
	results, err := s.pass(t.Context(), d, 42, Resume{})
	saved := recoveryTask(t, d)
	if err != nil || len(results) != 1 || saved.Reason != "authorization" || saved.RunID != task.RunID || saved.RepairRounds != 0 {
		t.Fatal(results, err, saved)
	}
}

func TestDependencyRetryRestart(t *testing.T) {
	d := offlineProject(t)
	d.cfg.Execution.MaxRetries = 1
	src := &dependencySource{offlineSource: &offlineSource{issue: platform.Issue{ID: 100, Number: 42, Eligible: true}}, failure: platform.ErrTransient}
	d.source = src
	now := time.Unix(1700000000, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := newScheduler(1)
	s.now = func() time.Time { return now }
	s.after = func(time.Duration) <-chan time.Time { cancel(); return nil }
	if _, err := s.pass(ctx, d, 42, Resume{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	d.db = openOfflineStore(t, d.home)
	task := recoveryTask(t, d)
	saved, err := d.db.ReadRetry(t.Context(), taskRetry(task))
	if err != nil || saved.Stage != "dependencies" || saved.Attempt != 1 || task.RunID != 0 {
		t.Fatal(saved, task, err)
	}
	// The new poll must not screen the issue ahead of the stored deadline.
	// Losing authorization during the wait must prevent coding.
	s = newScheduler(1)
	now = now.Add(10 * time.Second)
	s.now = func() time.Time { return now }
	waits := 0
	s.after = func(delay time.Duration) <-chan time.Time {
		waits++
		if delay != 20*time.Second {
			t.Error(delay)
		}
		src.revoked = true
		return time.After(0)
	}
	results, err := s.pass(t.Context(), d, 42, Resume{})
	if err != nil || waits != 1 || len(results) != 1 || results[0].Reason != "authorization" || recoveryTask(t, d).RunID != 0 {
		t.Fatal(results, waits, err)
	}
}

type failedBlockers struct {
	*offlineSource
	failure error
	calls   int
}

func (s *failedBlockers) Blockers(context.Context, string, int64) ([]platform.Dependency, error) {
	s.calls++
	return nil, s.failure
}

func TestDependencyFailurePersists(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		limit   int
		reason  string
	}{
		{"outage", platform.HTTPFailure(503, nil), 2, "retry_exhausted"},
		{"zero", platform.HTTPFailure(502, nil), 0, "retry_exhausted"},
		{"limit", platform.ErrRateLimit, 1, "rate_limit"},
		{"permission", platform.ErrPermission, 3, "permission"},
		{"credential", platform.ErrCredential, 3, "authentication"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := offlineProject(t)
			d.cfg.Execution.MaxRetries = tc.limit
			src := &failedBlockers{offlineSource: &offlineSource{issue: platform.Issue{Number: 42, ID: 100, Eligible: true}}, failure: tc.failure}
			d.source = src
			now := time.Unix(1700000000, 0)
			waits := 0
			for pass := range 2 {
				if pass == 1 {
					d.db = openOfflineStore(t, d.home)
				}
				s := newScheduler(1)
				s.now = func() time.Time { return now }
				s.after = func(delay time.Duration) <-chan time.Time {
					if delay != retryDelay(d.cfg.Execution.RetryInterval, waits) {
						t.Error(delay)
					}
					waits++
					now = now.Add(delay)
					return time.After(0)
				}
				results, err := s.pass(t.Context(), d, 42, Resume{})
				task := recoveryTask(t, d)
				if err != nil || len(results) != 1 || results[0].Phase != "Blocked" || task.Reason != tc.reason || task.Pending || task.RunID != 0 || task.RepairRounds != 0 {
					t.Fatal(pass, results, task, err)
				}
			}
			want := 0
			if platform.Retryable(tc.failure) {
				want = tc.limit
			}
			if waits != want || src.calls != want+1 {
				t.Fatal(waits, src.calls)
			}
		})
	}
}

type failedCI struct {
	*gates
	failure error
}

func (g failedCI) ObserveCI(context.Context, string, string, string) (platform.CI, error) {
	return platform.CI{}, g.failure
}

type failedAuthority struct {
	source
	failure error
}

func (s failedAuthority) RecheckIssue(context.Context, string, int64, []string) (platform.Issue, error) {
	return platform.Issue{}, s.failure
}

func TestCIAndTriggerRetryDeadline(t *testing.T) {
	now := time.Unix(1700000000, 0)
	limited := platform.WithRetryHint(platform.ErrRateLimit, http.Header{"Retry-After": {"600"}}, now)
	for _, tc := range []struct {
		name        string
		ci, trigger error
		stage       string
	}{
		{"ci later", limited, platform.HTTPFailure(503, nil), "ci"},
		{"trigger later", platform.ErrTransient, limited, "trigger"},
		{"denied", limited, platform.ErrPermission, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, g, task := pollingTask(t)
			d.remote = failedCI{g, tc.ci}
			d.source = failedAuthority{d.source, tc.trigger}
			d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
			s := newScheduler(1)
			s.now = func() time.Time { return now }
			results, err := s.pass(t.Context(), d, 42, Resume{})
			if err != nil || len(results) != 1 {
				t.Fatal(results, err)
			}
			saved, err := d.db.ReadRetry(t.Context(), taskRetry(task))
			if err != nil || saved.Stage != tc.stage {
				t.Fatal(saved, err)
			}
			if tc.stage == "" {
				if results[0].Reason != "permission" || saved.Attempt != 0 {
					t.Fatal(results, saved)
				}
			} else if saved.Attempt != 1 || saved.Reason != "rate_limit" || !saved.Due.Equal(now.Add(10*time.Minute)) {
				t.Fatal(saved)
			}
		})
	}
}

func TestLiveDependencyExhaustion(t *testing.T) {
	d := offlineProject(t)
	d.cfg.Execution.MaxRetries = 1
	src := &failedBlockers{offlineSource: &offlineSource{issue: platform.Issue{Number: 42, ID: 100, Eligible: true}}, failure: platform.HTTPFailure(503, nil)}
	d.source = src
	now := time.Unix(1700000000, 0)
	s := newScheduler(1)
	s.now = func() time.Time { return now }
	d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
	if _, err := s.pass(t.Context(), d, 0, Resume{}); err != nil || len(d.live.retries) != 1 {
		t.Fatal(err, d.live.retries)
	}
	now = now.Add(d.cfg.Execution.RetryInterval)
	for pass := range 2 {
		if pass == 1 {
			d.db = openOfflineStore(t, d.home)
			d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
		}
		results, err := s.pass(t.Context(), d, 0, Resume{})
		if err != nil || len(results) != 1 || results[0].Phase != "Blocked" || results[0].Reason != "retry_exhausted" || len(d.live.retries) != 0 || len(d.live.jobs) != 0 || src.calls != 2 {
			t.Fatal(pass, results, err, src.calls)
		}
	}
}

func TestUnchangedDependencyWaitResetsRetry(t *testing.T) {
	for _, mode := range []string{"manual", "live"} {
		t.Run(mode, func(t *testing.T) {
			d := offlineProject(t)
			d.cfg.Execution.MaxRetries = 1
			src := &dependencySource{offlineSource: &offlineSource{issue: platform.Issue{Number: 42, ID: 100, Eligible: true}}, links: map[int64][]int64{42: {41}}}
			d.source = src
			now := time.Unix(1700000000, 0)
			s := newScheduler(1)
			s.now = func() time.Time { return now }
			if mode == "live" {
				d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
			}
			wait := func() {
				t.Helper()
				results, err := s.pass(t.Context(), d, 42, Resume{})
				if err != nil || len(results) != 1 || results[0].Phase != "Waiting" || results[0].Reason != "awaiting merge #41" {
					t.Fatal(results, err)
				}
			}
			wait()
			task := recoveryTask(t, d)
			src.failure = platform.HTTPFailure(503, nil)
			if d.live != nil {
				if _, err := s.pass(t.Context(), d, 42, Resume{}); err != nil || len(d.live.retries) != 1 {
					t.Fatal(err, d.live.retries)
				}
				now = now.Add(d.cfg.Execution.RetryInterval)
				src.failure = nil
			} else {
				s.after = func(delay time.Duration) <-chan time.Time {
					now = now.Add(delay)
					src.failure = nil
					return time.After(0)
				}
			}
			wait()
			if got := recoveryTask(t, d); got.Version != task.Version {
				t.Fatal("wait changed task version", got)
			}
			d.db = openOfflineStore(t, d.home)
			s = newScheduler(1)
			s.now = func() time.Time { return now }
			src.failure = platform.HTTPFailure(503, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "live" {
				d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
			}
			s.after = func(time.Duration) <-chan time.Time { cancel(); return nil }
			results, err := s.pass(ctx, d, 42, Resume{})
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			saved, err := d.db.ReadRetry(t.Context(), taskRetry(task))
			if err != nil || saved.Stage != "dependencies" || saved.Attempt != 1 || !saved.Due.Equal(now.Add(d.cfg.Execution.RetryInterval)) {
				t.Fatal(results, saved, err)
			}
		})
	}
}

func TestLiveDependencyHandoffKeepsRetry(t *testing.T) {
	d := offlineProject(t)
	d.cfg.Execution.MaxRetries = 1
	src := &dependencySource{offlineSource: &offlineSource{issue: platform.Issue{Number: 42, ID: 100, Eligible: true}}, failure: platform.HTTPFailure(503, nil)}
	d.source = src
	d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
	now := time.Unix(1700000000, 0)
	s := newScheduler(1)
	s.now = func() time.Time { return now }
	s.active = 1
	ctx, cancel := context.WithCancel(t.Context())
	defer func() { cancel(); s.cancelPending(d.p.ID) }()
	if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	task := recoveryTask(t, d)
	now = now.Add(d.cfg.Execution.RetryInterval)
	src.failure = nil
	if _, err := s.pass(ctx, d, 42, Resume{}); err != nil || d.live.jobs[42] == nil {
		t.Fatal(err, d.live.jobs)
	}
	saved, err := d.db.ReadRetry(ctx, taskRetry(task))
	if err != nil || saved.Attempt != 1 || !saved.Due.Equal(now) {
		t.Fatal(saved, err)
	}
}
