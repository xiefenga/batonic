package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

type tracking interface {
	ObservePullRequest(context.Context, string, int64, int64, int64, string, string) (platform.Revision, error)
	ObserveCI(context.Context, string, string) (platform.CI, error)
}

// A foreground pass performs at most one agent run per issue. The slot is
// released between observations, even when review and CI finish separately.
func (d dispatcher) pass(ctx context.Context, number int64) ([]Result, error) {
	tracked, err := d.db.ListTracked(ctx, d.p.ID)
	if err != nil {
		return nil, err
	}
	var results []Result
	seen := make(map[int64]bool)
	for _, t := range tracked {
		if number != 0 && number != t.Issue {
			continue
		}
		seen[t.Issue] = true
		r, err := d.track(ctx, t)
		if err != nil {
			return results, err
		}
		results = append(results, r)
	}
	if seen[number] {
		return results, nil
	}
	initial, err := d.poll(ctx, number)
	for _, r := range initial {
		if !seen[r.Issue] {
			results = append(results, r)
		}
	}
	return results, err
}

func (d dispatcher) revision(ctx context.Context, t store.Task) (platform.Revision, error) {
	if d.lab != nil {
		return d.lab.revision(ctx, t)
	}
	return d.remote.ObservePullRequest(ctx, d.p.Repository, t.Issue, t.PullRequest, d.p.ReviewerID, t.Target, t.Branch)
}

func (d dispatcher) ci(ctx context.Context, t store.Task) (platform.CI, error) {
	if d.lab != nil {
		return d.lab.ObserveCI(ctx, labPull(t))
	}
	return d.remote.ObserveCI(ctx, d.p.Repository, t.HeadSHA)
}

// Retry reads only. A failed or ambiguous remote write is never replayed.
func (d dispatcher) observe(ctx context.Context, t store.Task) (platform.Revision, platform.CI, error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return platform.Revision{}, platform.CI{}, err
		}
		var ci platform.CI
		var ciErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			if d.cfg.CI.Mode != "disabled" && t.Phase != "Blocked" {
				ci, ciErr = d.ci(ctx, t)
			}
		}()
		r, err := d.revision(ctx, t)
		<-done
		if err == nil && (r.Merged || r.Closed || r.HeadSHA != t.HeadSHA || r.BaseSHA != t.BaselineSHA) {
			return r, ci, nil
		}
		// A pending review does not have to wait through CI retries.
		if err == nil && r.Verdict == "" && !t.Reviewed {
			if ciErr != nil {
				ci = platform.CI{HeadSHA: t.HeadSHA, State: "infrastructure"}
			}
			return r, ci, nil
		}
		if err == nil && ciErr == nil && ci.State != "infrastructure" {
			return r, ci, nil
		}
		if errors.Is(err, github.ErrReviewUncertain) || errors.Is(err, gitlab.ErrPullRequestUncertain) || attempt >= d.cfg.Execution.MaxRetries {
			if ciErr != nil {
				ci = platform.CI{HeadSHA: t.HeadSHA, State: "infrastructure"}
			}
			return r, ci, err
		}
		select {
		case <-ctx.Done():
			return platform.Revision{}, platform.CI{}, ctx.Err()
		case <-time.After(d.cfg.Execution.RetryInterval * time.Duration(1<<min(attempt, 4))):
		}
	}
}

func (d dispatcher) authorized(ctx context.Context, t store.Task) bool {
	i, err := d.source.RecheckIssue(ctx, d.p.Repository, t.Issue, d.labels())
	if err != nil || !i.Eligible || i.Number != t.Issue || t.CoderID != d.p.CoderID {
		return false
	}
	def, err := d.source.DefaultBranch(ctx, d.p.Repository)
	if err != nil {
		return false
	}
	target, err := targetBranch(i.Body, def)
	return err == nil && target == t.Target
}

func (d dispatcher) track(ctx context.Context, t store.Task) (Result, error) {
	if t.Paused || t.Cancelled {
		return result(t), nil
	}
	r, ci, err := d.observe(ctx, t)
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		if t.Phase == "Blocked" {
			return result(t), nil
		}
		b, e := d.db.Transition(ctx, t, "Blocked", "uncertain", "")
		return result(b), e
	}
	if r.Merged || r.Closed || t.Phase == "Blocked" {
		return d.terminal(ctx, t, r)
	}
	first := t.CIStarted == 0
	if d.cfg.CI.Mode != "disabled" && ci.HeadSHA == t.HeadSHA {
		t, err = d.db.ObserveCI(ctx, t, ci.State)
		if err != nil {
			return Result{}, err
		}
	}
	elapsed := time.Since(time.Unix(t.CIStarted, 0))
	facts := workflow.Evaluation{Head: t.HeadSHA, ObservedHead: r.HeadSHA, Base: t.BaselineSHA, ObservedBase: r.BaseSHA,
		Authorized: d.authorized(ctx, t), Verdict: r.Verdict, Reviewed: t.Reviewed, Mode: d.cfg.CI.Mode, CI: t.CIState, CIHead: ci.HeadSHA,
		AbsenceConfirmed: !first && elapsed >= min(30*time.Second, d.cfg.CI.Timeout/2), TimedOut: elapsed >= d.cfg.CI.Timeout,
		Rounds: t.RepairRounds, MaxRounds: d.cfg.Repair.MaxRounds}
	step := facts.Decide()
	var next store.Task
	switch step.Action {
	case workflow.Review, workflow.Repair:
		if t.Phase == "AwaitingMerge" {
			t, err = d.db.Transition(ctx, t, "Reviewing", "", r.IssueState)
			if err != nil {
				return Result{}, err
			}
		}
		next, err = d.executeFollowup(ctx, t, step.Action, ci.State == "failed")
	case workflow.AwaitMerge:
		next, err = d.db.Transition(ctx, t, "AwaitingMerge", "", r.IssueState)
	case workflow.Wait:
		next, err = d.db.Transition(ctx, t, "Reviewing", "", r.IssueState)
	default:
		next, err = d.db.Transition(ctx, t, "Blocked", step.Reason, r.IssueState)
	}
	if err != nil {
		return Result{}, err
	}
	// A completed review may already have changed the visible verdict.
	if step.Action == workflow.Review && next.Phase == "Reviewing" {
		if current, e := d.revision(ctx, next); e == nil && current.HeadSHA == next.HeadSHA && current.BaseSHA == next.BaselineSHA {
			r = current
		}
	}
	out := result(next)
	if next.HeadSHA == t.HeadSHA {
		out.CI, out.Verdict, out.OpenThreads = ci.State, r.Verdict, r.OpenThreads
		if d.cfg.CI.Mode == "disabled" {
			out.CI = "disabled"
		}
	}
	out.IssueState = r.IssueState
	return out, nil
}

// A confirmed merge ends execution even if the issue stayed open. Only
// the platform can report issue closure. Cleanup follows the durable update.
func (d dispatcher) terminal(ctx context.Context, t store.Task, r platform.Revision) (Result, error) {
	var err error
	switch {
	case r.Merged:
		t, err = d.db.Transition(ctx, t, "Done", "", r.IssueState)
	case r.Closed && t.Phase != "Blocked":
		t, err = d.db.Transition(ctx, t, "Blocked", "closed_unmerged", r.IssueState)
	}
	if err != nil {
		return Result{}, err
	}
	out := result(t)
	out.IssueState = r.IssueState
	out.OpenThreads = r.OpenThreads
	if r.Merged {
		if r.MergedByType == "User" {
			out.Cleanup = d.cleanup(ctx, t, r)
		} else {
			out.Cleanup = "worktrees retained (merging user could not be verified)"
		}
	}
	return out, nil
}
