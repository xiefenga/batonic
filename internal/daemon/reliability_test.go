package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
)

type flakyRevision struct {
	*gates
	failures []error
	calls    int
}

func (f *flakyRevision) ObservePullRequest(context.Context, string, int64, int64, int64, string, string) (platform.Revision, error) {
	f.calls++
	if len(f.failures) > 0 {
		err := f.failures[0]
		f.failures = f.failures[1:]
		return platform.Revision{}, err
	}
	return f.r, nil
}

func TestReadAttempts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures []error
		reason   string
		retries  int
	}{
		{"recovered", []error{platform.ErrRateLimit, platform.ErrTransient}, "", 2},
		{"exhausted", []error{platform.ErrTransient, platform.ErrRateLimit, platform.ErrTransient}, "retry_exhausted", 2},
		{"denied", []error{platform.ErrPermission}, "permission", 0},
		{"expired", []error{platform.ErrCredential}, "authentication", 0},
		{"unverified", []error{errors.New("inconsistent facts")}, "uncertain", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, g, task := gatedTask(t)
			d.cfg.Execution.MaxRetries = 2
			d.cfg.CI.Mode = "disabled"
			f := &flakyRevision{gates: g, failures: tc.failures}
			d.remote = f
			s := newScheduler(1)
			waits := 0
			s.after = func(delay time.Duration) <-chan time.Time {
				if delay != d.cfg.Execution.RetryInterval<<waits {
					t.Error(delay)
				}
				waits++
				ch := make(chan time.Time)
				close(ch)
				return ch
			}
			results, err := s.pass(t.Context(), d, 42, Resume{})
			saved := recoveryTask(t, d)
			if err != nil || len(results) != 1 || saved.Reason != tc.reason || saved.RepairRounds != 0 || saved.RunID != task.RunID || waits != tc.retries || f.calls != tc.retries+1 || (tc.reason == "" && saved.Phase != "AwaitingMerge") {
				t.Fatal(results, err, saved, waits, f.calls)
			}
		})
	}
}

func TestCancelReadBackoff(t *testing.T) {
	d, g, task := gatedTask(t)
	d.remote = &flakyRevision{gates: g, failures: []error{platform.ErrRateLimit}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := newScheduler(1)
	s.after = func(time.Duration) <-chan time.Time { cancel(); return nil }
	if _, err := s.pass(ctx, d, 42, Resume{}); !errors.Is(err, context.Canceled) || recoveryTask(t, d).Version != task.Version || s.active != 0 {
		t.Fatal(err)
	}
}

func TestStoppedHistory(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"reassigned or label removed", "authorization"}, {"closed issue", "authorization"}, {"unexpected merged head", "head_changed"}, {"conflict", "merge_conflict"}, {"base drift", "base_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, g, task := gatedTask(t)
			src := d.source.(*offlineSource)
			original := g.r
			switch tc.name {
			case "closed issue":
				g.r.IssueState = "CLOSED"
			case "unexpected merged head":
				g.r.Merged = true
				g.r.HeadSHA = task.BaselineSHA
			case "base drift":
				g.r.BaseSHA = task.HeadSHA
			case "conflict":
				g.r.Conflict = true
			default:
				src.revoked = true
			}
			for range 3 {
				if got := reviewPass(t, d, "Blocked"); got.Reason != tc.reason {
					t.Fatal(got)
				}
				// Reopen or restore the trigger and replay the same issue.
				src.revoked = false
				g.r = original
				g.r.Verdict = ""
			}
			saved := recoveryTask(t, d)
			if saved.ID != task.ID || saved.RunID != task.RunID || saved.RepairRounds != 0 {
				t.Fatal(saved)
			}
		})
	}
}

func TestPendingMergeability(t *testing.T) {
	d, g, _ := gatedTask(t)
	g.r.MergePending = true
	g.ci.State = "passed"
	reviewPass(t, d, "Reviewing")
	g.r.MergePending = false
	reviewPass(t, d, "AwaitingMerge")
}

func TestLateOutcomeAfterRevocation(t *testing.T) {
	d, c := acceptanceFixture(t, "release/1.5")
	c.after = func(c *offlineCoder) { c.publish(); c.source.ambiguous = true }
	if _, err := d.run(t.Context(), 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	task := recoveryTask(t, d)
	c.source.ambiguous = false
	c.source.revoked = true
	d.remote = &gates{r: platform.Revision{HeadSHA: task.HeadSHA, BaseSHA: task.BaselineSHA, IssueState: "OPEN"}}
	d.cfg.CI.Mode = "disabled"
	for range 2 {
		results, err := d.run(t.Context(), 42, Resume{})
		if err != nil || len(results) != 1 || results[0].Reason != "authorization" || c.starts != 1 || c.writes != 1 {
			t.Fatal(results, err)
		}
		c.source.revoked = false
	}
}

type flakySource struct {
	*offlineSource
	scans, baselines int
}

func (s *flakySource) PollIssues(ctx context.Context, repo string, labels []string) ([]platform.Issue, error) {
	s.scans++
	if s.scans == 1 {
		return nil, platform.ErrRateLimit
	}
	return s.offlineSource.PollIssues(ctx, repo, labels)
}

func (s *flakySource) BranchSHA(ctx context.Context, repo, branch string) (string, error) {
	s.baselines++
	if s.baselines == 1 {
		return "", platform.ErrTransient
	}
	return s.offlineSource.BranchSHA(ctx, repo, branch)
}

func TestClaimSurvivesReadFailures(t *testing.T) {
	d, c := acceptanceFixture(t, "release/1.5")
	c.after = (*offlineCoder).publish
	src := &flakySource{offlineSource: c.source}
	d.source = src
	s := newScheduler(1)
	waits := 0
	s.after = func(time.Duration) <-chan time.Time {
		waits++
		ch := make(chan time.Time)
		close(ch)
		return ch
	}
	results, err := s.pass(t.Context(), d, 0, Resume{})
	if err != nil || len(results) != 1 || results[0].Phase != "Reviewing" || waits != 2 || src.scans != 2 || c.starts != 1 || c.writes != 1 {
		t.Fatal(results, err, waits, c.starts, c.writes)
	}
}

func TestRetryDelayCap(t *testing.T) {
	if retryDelay(time.Second, 100) != 16*time.Second || retryDelay(1<<62, 4) <= 0 {
		t.Fatal("unbounded or overflowing delay")
	}
}

func TestCredentialGuard(t *testing.T) {
	d, c := acceptanceFixture(t, "main")
	ctx := t.Context()
	c.after = func(c *offlineCoder) {
		if _, write := d.runAccess(ctx, c.task); !write {
			t.Error("reserved turn denied")
		}
		c.source.revoked = true
		if allowed, _ := d.runAccess(ctx, c.task); allowed {
			t.Error("revoked trigger accepted")
		}
		c.source.revoked = false
		c.source.baseline = c.task.HeadSHA
		if allowed, _ := d.runAccess(ctx, c.task); allowed {
			t.Error("changed base accepted")
		}
		c.source.baseline = c.task.BaselineSHA
		c.source.revoked = true
	}
	results, err := d.run(ctx, 42, Resume{})
	if err != nil || len(results) != 1 || results[0].Reason != "authorization" {
		t.Fatal(results, err)
	}
	c.source.revoked = false
	if allowed, _ := d.runAccess(ctx, c.task); allowed {
		t.Fatal("ended run retained access")
	}
}

func TestRepairCredentialRevision(t *testing.T) {
	d, g, task := gatedTask(t)
	active, local := unpushedRepair(t, d)
	for _, tc := range []struct {
		head              string
		conflict, allowed bool
	}{
		{task.HeadSHA, false, true}, {task.BaselineSHA, false, false}, {local, false, true}, {local, true, false},
	} {
		g.r.HeadSHA, g.r.Conflict = tc.head, tc.conflict
		if _, write := d.runAccess(t.Context(), active); write != tc.allowed {
			t.Fatal(tc, write)
		}
	}
}
