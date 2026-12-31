package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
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
	r := f.r
	r.TargetSHA = r.BaseSHA
	return r, nil
}

func TestReadAttempts(t *testing.T) {
	t.Parallel()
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
			t.Parallel()
			d, g, task := pollingTask(t)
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
	t.Parallel()
	d, g, task := pollingTask(t)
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
	t.Parallel()
	for _, tc := range []struct{ name, reason string }{
		{"reassigned or label removed", "authorization"}, {"closed issue", "authorization"}, {"unexpected merged head", "uncertain"}, {"unexpected push", "head_changed"}, {"conflict", "merge_conflict"}, {"base drift", "uncertain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, g, task := pollingTask(t)
			src := d.source.(*offlineSource)
			original := g.r
			switch tc.name {
			case "closed issue":
				g.r.IssueState = "CLOSED"
			case "unexpected push":
				g.r.HeadSHA = task.BaselineSHA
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

func TestLateOutcomeAfterRevocation(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"authority", "incomplete", "cancelled"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			d, c, task := ambiguousImplementation(t, "release/1.5")
			g := &gates{r: platform.Revision{HeadSHA: task.HeadSHA, BaseSHA: task.BaselineSHA, IssueState: "OPEN"}}
			d.cfg.CI.Mode = "disabled"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if kind == "authority" {
				c.source.revoked = true
				d.remote = g
			} else {
				remote := &reopeningPull{gates: g}
				if kind == "cancelled" {
					remote.cancel = cancel
				}
				d.remote = remote
			}
			if _, err := d.run(ctx, 42, Resume{}); err != nil && (kind != "cancelled" || !errors.Is(err, context.Canceled)) {
				t.Fatal(err)
			}
			if saved := recoveryTask(t, d); saved.Reason != "authorization" || kind != "authority" && saved.IssueState != "closed" {
				t.Fatal(saved)
			}
			c.source.revoked = false
			d = reopenPoll(t, d)
			for range 2 {
				results, err := d.run(t.Context(), 42, Resume{})
				if err != nil || len(results) != 1 || results[0].Reason != "authorization" || c.starts != 0 || c.writes != 0 {
					t.Fatal(results, err)
				}
			}
		})
	}
}

func TestRepairFallbackRevocation(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"candidate", "saved"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			d, g, _ := gatedTask(t)
			active, local := unpushedRepair(t, d)
			if err := d.db.ConfirmExit(t.Context(), active); err != nil {
				t.Fatal(err)
			}
			g.r.HeadSHA = local
			g.r.Verdict = ""
			d.remote = &reopeningPull{gates: g, fallback: stage == "saved"}
			d.cfg.CI.Mode = "disabled"
			for range 3 {
				if got := reviewPass(t, d, "Blocked"); got.Reason != "authorization" {
					t.Fatal(got)
				}
				if saved := recoveryTask(t, d); saved.RunID != active.RunID || saved.HeadSHA != active.HeadSHA {
					t.Fatal(saved)
				}
			}
		})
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
	t.Parallel()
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

type unavailableIssue struct{ source }

func (unavailableIssue) RecheckIssue(context.Context, string, int64, []string) (platform.Issue, error) {
	return platform.Issue{}, platform.ErrTransient
}

func TestCredentialGuard(t *testing.T) {
	d, c := acceptanceFixture(t, "main")
	ctx := t.Context()
	var guard *turnGuard
	start := d.start
	d.start = func(ctx context.Context, t store.Task) (coder, error) {
		server, err := start(ctx, t)
		guard = &turnGuard{coder: server, d: d, run: t}
		return guard, err
	}
	c.after = func(c *offlineCoder) {
		c.source.baseline = c.task.HeadSHA
		if guard.allowToken(ctx) {
			t.Error("changed base accepted")
		}
		c.source.baseline = c.task.BaselineSHA
		guard.d.source = unavailableIssue{d.source}
		if guard.allowToken(ctx) {
			t.Error("failed read authorized a write")
		}
		guard.d.source = d.source
		if !guard.allowToken(ctx) {
			t.Error("reserved turn denied")
		}
		c.source.revoked = true
		if guard.allowToken(ctx) {
			t.Error("revoked trigger accepted")
		}
		c.source.revoked = false
		if guard.allowToken(ctx) {
			t.Error("reapplied trigger restored a revoked run")
		}
		if saved, err := d.db.Task(ctx, d.p.ID, 42); err != nil || !saved.Revoked {
			t.Error("revocation not persisted during prompt")
		}
	}
	results, err := d.run(ctx, 42, Resume{})
	if err != nil || len(results) != 1 || results[0].Reason != "authorization" {
		t.Fatal(results, err)
	}
	saved := recoveryTask(t, d)
	proof, err := d.db.Recovery(ctx, saved)
	if err != nil || !proof.Exited || saved.Reason != "authorization" || c.turns != 1 {
		t.Fatal(saved, proof, err)
	}
	if guard.allowToken(ctx) {
		t.Fatal("ended run retained access")
	}
}

func TestRepairCredentialRevision(t *testing.T) {
	t.Parallel()
	d, g, task := gatedTask(t)
	active, local := unpushedRepair(t, d)
	for _, tc := range []struct {
		head              string
		conflict, allowed bool
	}{
		{task.HeadSHA, false, true}, {task.BaselineSHA, false, false}, {local, false, true}, {local, true, false},
	} {
		g.r.HeadSHA, g.r.Conflict = tc.head, tc.conflict
		d.source.(*offlineSource).pr.HeadSHA = tc.head
		guard := &turnGuard{d: d, run: active}
		guard.turn.Store(&active)
		if write := guard.allowToken(t.Context()); write != tc.allowed {
			t.Fatal(tc, write)
		}
	}
}

type incompleteApproval struct{ *gates }

func (f incompleteApproval) ObservePullRequest(context.Context, string, int64, int64, int64, string, string) (platform.Revision, error) {
	return f.r, platform.ErrTransient
}
func (f incompleteApproval) ObserveCI(context.Context, string, string, string) (platform.CI, error) {
	return f.ci, platform.ErrTransient
}

func TestTransientReadCannotClearFindingsOrApprove(t *testing.T) {
	d, g, task := pollingTask(t)
	d.cfg.Execution.MaxRetries = 1
	d.queueRun = func(store.Task) { t.Fatal("incomplete read dispatched") }
	ctx := t.Context()
	g.r.Verdict, g.r.Conflict, g.ci.State = "CHANGES_REQUESTED", true, "failed"
	if _, _, err := d.observe(ctx, task, 0); err != nil {
		t.Fatal(err)
	}
	g.r.Verdict, g.r.Conflict, g.ci.State = "APPROVED", false, "passed"
	d.remote = incompleteApproval{g}
	var retry retryRead
	if _, err := d.track(ctx, task, 0); !errors.As(err, &retry) {
		t.Fatal(err)
	}
	rows, err := store.ReadStatus(ctx, d.home, false, task.Issue)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	got := rows[0]
	if got.Review != "changes requested" || got.Mergeability != "conflict" || got.CIState != "failed" ||
		!got.ReviewUnknown || !got.CIUnknown || !got.MergeUnknown || got.Version != task.Version || got.RunID != task.RunID || got.RepairRounds != 0 || got.Phase == "AwaitingMerge" {
		t.Fatal(got)
	}
}
