package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
)

type gates struct {
	r     github.Revision
	ci    github.CI
	calls int
}

func (g *gates) ObservePullRequest(context.Context, string, int64, int64, int64, string, string) (github.Revision, error) {
	r := g.r
	r.TargetSHA = r.BaseSHA
	return r, nil
}
func (g *gates) VerifyTarget(_ context.Context, _, baseline, previous, recorded, tip string) error {
	if baseline != previous || previous != recorded || recorded != tip {
		return github.ErrReviewUncertain
	}
	return nil
}
func (g *gates) ObserveCI(context.Context, string, string, string) (github.CI, error) {
	g.calls++
	return g.ci, nil
}
func gatedTask(t *testing.T) (dispatcher, *gates, store.Task) {
	t.Helper()
	d, c := acceptanceFixture(t, "main")
	return withGates(d, seedReview(t.Context(), t, d, c))
}

// Observation-only tests exercise real reservations, exit proof and durable
// state. They need no checkout, fetch or commit to supply platform facts.
func pollingTask(t *testing.T) (dispatcher, *gates, store.Task) {
	t.Helper()
	d := offlineProject(t)
	src := &offlineSource{target: "main", baseline: strings.Repeat("a", 40), issue: github.Issue{ID: 100, Number: 42, Eligible: true, Title: "Implement change"},
		pr: &github.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: strings.Repeat("b", 40)}}
	d.source = src
	path, err := d.tree(42).CodingPath(t.Context(), src.baseline)
	if err != nil {
		t.Fatal(err)
	}
	task := recordImplementation(t.Context(), t, d, &offlineCoder{t: t, source: src}, path)
	return withGates(d, task)
}

func withGates(d dispatcher, task store.Task) (dispatcher, *gates, store.Task) {
	g := &gates{r: github.Revision{BaseSHA: task.BaselineSHA, HeadSHA: task.HeadSHA, Verdict: "APPROVED", IssueState: "OPEN"}, ci: github.CI{State: "absent", HeadSHA: task.HeadSHA}}
	d.remote = g
	return d, g, task
}
func TestCIObservationWindow(t *testing.T) {
	d, g, task := pollingTask(t)
	ctx := t.Context()
	pass := func(want string) {
		t.Helper()
		out, err := d.track(ctx, task, 0)
		if err != nil || out.Phase != want {
			t.Fatal(out, err)
		}
		task, err = d.db.Task(ctx, d.p.ID, task.Issue)
		if err != nil {
			t.Fatal(err)
		}
	}
	// A later observation must independently confirm absence.
	d.cfg.CI.Timeout = time.Hour
	pass("Reviewing")
	d.cfg.CI.Timeout = time.Nanosecond
	pass("AwaitingMerge")
	d.cfg.CI.Mode = "required"
	pass("Blocked")
	if g.calls != 3 || task.Reason != "ci_timeout" || task.RepairRounds != 0 {
		t.Fatal(g.calls, task)
	}
}
func TestDisabledCI(t *testing.T) {
	d, g, task := pollingTask(t)
	d.cfg.CI.Mode = "disabled"
	g.r.OpenThreads = 2
	out, err := d.track(t.Context(), task, 0)
	if err != nil || g.calls != 0 || out.Phase != "AwaitingMerge" || out.OpenThreads != 2 {
		t.Fatal(out, err)
	}
}

func TestPollDashboardEvidence(t *testing.T) {
	d, g, task := pollingTask(t)
	ctx := t.Context()
	g.ci = github.CI{HeadSHA: task.HeadSHA, State: "pending", Passed: 2, Total: 3}
	for _, title := range []string{"Initial", "Renamed"} {
		d.source.(*offlineSource).issue.Title = title
		if _, err := d.track(ctx, task, 0); err != nil {
			t.Fatal(err)
		}
		var err error
		task, err = d.db.Task(ctx, d.p.ID, task.Issue)
		if err != nil {
			t.Fatal(err)
		}
		view, err := store.ReadDashboard(ctx, d.home, task.Issue)
		if err != nil || len(view.Tasks) != 1 {
			t.Fatal(err)
		}
		got := view.Tasks[0]
		if got.Title != title || got.Review != "approved" || got.Passed != 2 || got.Total != 3 || got.Phase != "Reviewing" {
			t.Fatal(got)
		}
	}
}

func TestBlockedPollRetainsIndependentFindings(t *testing.T) {
	d, g, task := pollingTask(t)
	ctx := t.Context()
	g.r.Verdict = "CHANGES_REQUESTED"
	g.r.Conflict = true
	g.ci.State = "failed"
	d.queueRun = func(store.Task) { t.Fatal("conflict queued writer") }
	for i := range 3 {
		if i == 2 {
			g.ci.State = "infrastructure"
		}
		out, err := d.track(ctx, task, 0)
		if err != nil || out.Reason != "merge_conflict" {
			t.Fatal(out, err)
		}
		rows, err := store.ReadStatus(ctx, d.home, false, task.Issue)
		if err != nil || len(rows) != 1 {
			t.Fatal(rows, err)
		}
		got := rows[0]
		if got.Mergeability != "conflict" || got.CIState != g.ci.State || got.Review != "changes requested" || got.RepairRounds != 0 || got.RunID != task.RunID || i > 0 && got.Version != task.Version {
			t.Fatal(got)
		}
		task, err = d.db.Task(ctx, task.ProjectID, task.Issue)
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestRecheckCIBlock(t *testing.T) {
	for _, tc := range []struct{ name, phase, reason string }{
		{"target", "Blocked", "base_changed"},
		{"approval", "AwaitingMerge", ""}, {"conflict", "Blocked", "merge_conflict"}, {"revoked", "Blocked", "authorization"}, {"stale", "Blocked", "ci_infrastructure"}, {"limit", "Blocked", "repair_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, g, task := pollingTask(t)
			d.cfg.Execution.MaxRetries = 0
			g.ci.State = "infrastructure"
			reviewPass(t, d, "Blocked")
			g.ci.State = "passed"
			g.ci.Detail = "Windows cancelled, optional, ignored"
			switch tc.name {
			case "target":
				d.source.(*offlineSource).issue.Body = "Target branch: next"
			case "conflict":
				g.r.Conflict = true
				g.r.Verdict = "CHANGES_REQUESTED"
			case "revoked":
				d.source.(*offlineSource).revoked = true
			case "stale":
				g.ci.HeadSHA = task.BaselineSHA
			case "limit":
				g.r.Verdict = "CHANGES_REQUESTED"
				d.cfg.Repair.MaxRounds = 0
			}
			for range 2 {
				if got := reviewPass(t, d, tc.phase); got.Reason != tc.reason || got.Rounds != 0 {
					t.Fatal(got)
				}
			}
			if tc.name == "conflict" {
				rows, err := store.ReadStatus(t.Context(), d.home, true, 42)
				if err != nil || len(rows) != 1 || rows[0].Review != "changes requested" || rows[0].CIDetail != g.ci.Detail {
					t.Fatal(rows, err)
				}
			}
		})
	}
}

func TestCIBlockSurvivesReopenedPull(t *testing.T) {
	d, g, _ := pollingTask(t)
	d.cfg.Execution.MaxRetries = 0
	d.queueRun = func(store.Task) { t.Fatal("queued repair after closure") }
	g.ci.State = "infrastructure"
	if got := reviewPass(t, d, "Blocked"); got.Reason != "ci_infrastructure" {
		t.Fatal(got)
	}
	g.r.Verdict = "CHANGES_REQUESTED"
	for _, closed := range []bool{true, false, false} {
		g.r.Closed = closed
		if !closed {
			g.ci.State = "passed"
		}
		if got := reviewPass(t, d, "Blocked"); got.Reason != "closed_unmerged" || got.Rounds != 0 {
			t.Fatal(got)
		}
	}
}

func TestCIBlockSurvivesRestoredHead(t *testing.T) {
	d, g, task := pollingTask(t)
	d.cfg.Execution.MaxRetries = 0
	d.queueRun = func(store.Task) { t.Fatal("queued repair after unexpected head") }
	g.ci.State = "infrastructure"
	if got := reviewPass(t, d, "Blocked"); got.Reason != "ci_infrastructure" {
		t.Fatal(got)
	}
	g.ci.State = "passed"
	g.r.Verdict = "CHANGES_REQUESTED"
	for _, head := range []string{strings.Repeat("c", 40), task.HeadSHA, task.HeadSHA} {
		g.r.HeadSHA = head
		if got := reviewPass(t, d, "Blocked"); got.Reason != "head_changed" || got.Rounds != 0 {
			t.Fatal(got)
		}
	}
}
