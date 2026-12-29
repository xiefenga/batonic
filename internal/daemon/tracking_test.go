package daemon

import (
	"context"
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
func (g *gates) ObserveCI(context.Context, string, string) (github.CI, error) {
	g.calls++
	return g.ci, nil
}
func gatedTask(t *testing.T) (dispatcher, *gates, store.Task) {
	t.Helper()
	d, c := acceptanceFixture(t, "main")
	c.after = (*offlineCoder).publish
	if _, err := d.poll(t.Context(), 42); err != nil {
		t.Fatal(err)
	}
	task, err := d.db.Task(t.Context(), d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	g := &gates{r: github.Revision{BaseSHA: task.BaselineSHA, HeadSHA: task.HeadSHA, Verdict: "APPROVED", IssueState: "OPEN"}, ci: github.CI{State: "absent", HeadSHA: task.HeadSHA}}
	d.remote = g
	return d, g, task
}
func TestCIObservationWindow(t *testing.T) {
	d, g, task := gatedTask(t)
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
	d, g, task := gatedTask(t)
	d.cfg.CI.Mode = "disabled"
	g.r.OpenThreads = 2
	out, err := d.track(t.Context(), task, 0)
	if err != nil || g.calls != 0 || out.Phase != "AwaitingMerge" || out.OpenThreads != 2 {
		t.Fatal(out, err)
	}
}
