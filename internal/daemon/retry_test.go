package daemon

import (
	"context"
	"errors"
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
