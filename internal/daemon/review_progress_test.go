package daemon

import (
	"context"
	"errors"
	"testing"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

type silentReview struct {
	*offlineFollowup
	prompt func()
}

func (p *silentReview) Prompt(context.Context, string) (agent.Turn, error) {
	p.prompt()
	return agent.Turn{StopReason: "end_turn"}, nil
}

func silentFixture(t *testing.T, limit int, prompt func()) (dispatcher, *offlineTracking) {
	t.Helper()
	d, r := reviewFixture(t)
	d.cfg.Execution.MaxTurns = limit
	d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
		if purpose != "review" {
			t.Fatal(purpose)
		}
		ref := agent.Reference{Role: agent.Reviewer, Agent: run.Agent, Workspace: path, ID: "silent"}
		return &silentReview{&offlineFollowup{offlineTracking: r, run: run, ref: ref, restore: run.Reviewed}, prompt}, nil
	}
	return d, r
}

func TestReviewProgress(t *testing.T) {
	for _, tc := range []struct {
		name        string
		limit, want int
	}{{"unchanged", 10, 2}, {"small", 1, 1}, {"new evidence", 10, 4}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			calls := 0
			var remote *offlineTracking
			d, r := silentFixture(t, tc.limit, func() {
				calls++
				if tc.want == 4 && calls == 2 {
					remote.revision.OwnerInputs = "a b c"
				} else if calls == 1 {
					remote.revision.OwnerInputs = "b a a"
				} else if calls == 3 {
					remote.revision.OwnerInputs = "b a"
				}
			})
			remote = r
			r.revision.OwnerInputs = "a b"
			if out := reviewPass(t, d, "Blocked"); out.Reason != "review_missing" || calls != tc.want {
				t.Fatal(out, calls)
			}
			d = reopenPoll(t, d)
			reviewPass(t, d, "Blocked")
			old := recoveryTask(t, d)
			resume := func(run store.Task) error { _, err := d.resumeReview(ctx, 42, run.RunID, run.HeadSHA); return err }
			r.revision.OwnerInputs = "a b"
			if tc.want == 4 {
				r.revision.OwnerInputs = "c a b"
			}
			if err := resume(old); !errors.Is(err, store.ErrStale) {
				t.Fatal(err)
			}
			r.revision.OwnerInputs += " host-test"
			r.revision.HeadSHA = old.BaselineSHA
			if err := resume(old); !errors.Is(err, store.ErrStale) {
				t.Fatal(err)
			}
			r.revision.HeadSHA = old.HeadSHA
			r.source.revoked = true
			if err := resume(old); !errors.Is(err, store.ErrStale) {
				t.Fatal(err)
			}
			r.source.revoked = false
			if err := resume(old); err != nil {
				t.Fatal(err)
			}
			next := recoveryTask(t, d)
			if calls != tc.want+1 || next.Turns != 1 || next.RunID == old.RunID || next.Reason != "review_missing" || next.RepairRounds != 0 {
				t.Fatal(next, calls)
			}
			for _, run := range []store.Task{old, next} {
				if err := resume(run); !errors.Is(err, store.ErrStale) {
					t.Fatal(err)
				}
			}
			r.revision.Verdict = "APPROVED"
			reviewPass(t, d, "Reviewing")
		})
	}
}

type lateReview struct {
	*offlineTracking
	reads, at int
	verdict   string
}

func (r *lateReview) ObservePullRequest(ctx context.Context, repo string, issue, pr, reviewer int64, target, branch string) (platform.Revision, error) {
	r.reads++
	if r.reads == r.at {
		r.revision.Verdict = r.verdict
	}
	return r.offlineTracking.ObservePullRequest(ctx, repo, issue, pr, reviewer, target, branch)
}

func TestLateReviewContinuation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		at      int
		verdict string
	}{{"before reservation", 1, "APPROVED"}, {"before launch", 2, "APPROVED"}, {"after restore", 3, "CHANGES_REQUESTED"}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			d, r := silentFixture(t, 10, func() { calls++ })
			reviewPass(t, d, "Blocked")
			old := recoveryTask(t, d)
			r.revision.OwnerInputs = "new"
			d.remote = &lateReview{r, 0, tc.at, tc.verdict}
			out, err := d.resumeReview(t.Context(), 42, old.RunID, old.HeadSHA)
			next := recoveryTask(t, d)
			if err != nil || out.Phase != "Reviewing" || calls != 2 || next.RepairRounds != 0 || tc.at > 1 && next.Turns != 0 {
				t.Fatal(out, err, next, calls)
			}
			if _, err = d.resumeReview(t.Context(), 42, old.RunID, old.HeadSHA); !errors.Is(err, store.ErrStale) {
				t.Fatal(err)
			}
		})
	}
}
