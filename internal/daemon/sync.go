package daemon

import (
	"context"
	"errors"
	"strings"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/prompt"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

type syncEvidence struct {
	target, verdict, ci string
}

func (e syncEvidence) combined() bool {
	return e.verdict == "CHANGES_REQUESTED" || e.verdict == "LOCAL_CHANGES" || e.ci == "failed"
}

// Admission uses the scheduler's observation. Execution and publication
// must each verify that the evidence still matches the reserved attempt.
func (d dispatcher) refreshSyncEvidence(ctx context.Context, t store.Task, r platform.Revision) (syncEvidence, string) {
	var ci platform.CI
	if d.cfg.CI.Mode != "disabled" {
		var err error
		ci, err = d.pollCI(ctx, t)
		if err != nil {
			return syncEvidence{}, "merge_conflict"
		}
		d.recordStatus(ctx, t, r, nil, &ci)
	}
	if ok, err := d.authority(ctx, t); !ok {
		return syncEvidence{}, codingFailure(err)
	}
	return d.syncEvidence(ctx, t, &r, ci)
}

// Keep the latest issue state for a durable authorization block even
// when GitLab returns only a partial revision alongside the denial.
func (d dispatcher) syncEvidence(ctx context.Context, t store.Task, r *platform.Revision, ci platform.CI) (syncEvidence, string) {
	e := syncEvidence{target: r.TargetSHA, verdict: r.Verdict}
	if d.lab != nil && d.cfg.CI.Mode != "disabled" {
		latest, err := d.revision(ctx, t)
		if triggerRevoked(latest, err) {
			r.IssueState = latest.IssueState
			return e, "authorization"
		}
		if err != nil || latest.Closed || latest.Merged || latest.TargetSHA != r.TargetSHA || latest.Verdict != r.Verdict || !r.Conflict {
			return e, "merge_conflict"
		}
		*r = latest
	}
	if r.HeadSHA != t.HeadSHA {
		return e, "head_changed"
	}
	if r.BaseSHA != t.BaselineSHA || !r.Conflict || e.target == "" || e.target == t.BaselineSHA || e.target == t.HeadSHA {
		return e, "merge_conflict"
	}
	if t.Branch == "" || t.Branch == t.Target || !strings.EqualFold(r.IssueState, "open") {
		return e, "authorization"
	}
	if t.Reviewed && e.verdict == "" {
		return e, "review_missing"
	}
	if e.verdict != "" && e.verdict != "APPROVED" && e.verdict != "CHANGES_REQUESTED" && e.verdict != "LOCAL_CHANGES" && e.verdict != "LOCAL_PASS" {
		return e, "review_conflict"
	}
	if (t.Phase != "Repairing" || t.Turns == 0) && t.RepairRounds >= d.cfg.Repair.MaxRounds {
		return e, "repair_limit"
	}
	if d.cfg.CI.Mode != "disabled" {
		if ci.HeadSHA != t.HeadSHA {
			return e, "merge_conflict"
		}
		e.ci = ci.State
		switch ci.State {
		case "passed", "failed", "absent", "empty", "pending":
		default:
			return e, "merge_conflict"
		}
		if ci.HasFailure && ci.State != "failed" {
			return e, "merge_conflict"
		}
	}
	return e, ""
}

func (d dispatcher) syncConflict(ctx context.Context, t store.Task, r platform.Revision, ci platform.CI, attempt int) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	block := func(reason string) (Result, error) {
		if reason == t.Reason {
			return result(t), nil
		}
		b, err := d.transition(ctx, t, "Blocked", reason, r.IssueState)
		return result(b), err
	}
	allowed, err := d.authority(ctx, t)
	if platform.Retryable(err) && attempt < d.cfg.Execution.MaxRetries {
		return Result{}, retryRead{"trigger", err}
	}
	if err != nil && !errors.Is(err, platform.ErrTriggerRevoked) {
		return block(codingFailure(err))
	}
	if !allowed {
		return d.blockAuthorization(ctx, t, r.IssueState)
	}
	e, why := d.syncEvidence(ctx, t, &r, ci)
	if why == "authorization" {
		return d.blockAuthorization(ctx, t, r.IssueState)
	}
	if why != "" {
		return block(why)
	}
	run, err := d.db.Recovery(ctx, t)
	if err != nil {
		return Result{}, err
	}
	if !run.Exited || run.Uncertain || run.Observed && t.Reason != "merge_conflict" {
		return block("sync_unverified")
	}
	f, why := d.plan(ctx, t, workflow.Repair, e.ci == "failed")
	if why != "" {
		return block(why)
	}
	if !f.clean(ctx, t) {
		return block("workspace")
	}
	if d.queueRun != nil {
		d.queueRun(t)
		return result(t), nil
	}
	f.prepared = true
	f.sync = e
	f.findings = workflow.RepairContext{Conflict: true, ChangesRequested: e.verdict == "CHANGES_REQUESTED" || e.verdict == "LOCAL_CHANGES", Failed: e.ci == "failed"}
	details := prompt.Revision{Repository: d.p.Repository, Issue: t.Issue, PullRequest: t.PullRequest, Branch: t.Branch, Target: t.Target, HeadSHA: t.HeadSHA}
	if d.lab != nil {
		details.ProjectID = d.p.RepositoryID
	}
	f.messages.Initial = prompt.Sync(details, e.target, e.verdict, e.ci)
	active, err := d.observations.commit(func() (store.Task, error) {
		return d.db.BeginSync(ctx, t, e.target, f.name, e.combined(), d.cfg.Repair.MaxRounds)
	})
	if errors.Is(err, store.ErrStale) && d.active(ctx, t) {
		return block("sync_unverified")
	}
	if err != nil {
		return Result{}, err
	}
	next, err := d.finishFollowup(ctx, active, f)
	return result(next), err
}

// publishSync runs only after the agent and its read-only transport exit.
// Reconcile a lost push response exactly like a lost repair response.
func (d dispatcher) publishSync(ctx context.Context, t store.Task, e syncEvidence) (string, string) {
	tree := d.tree(t.Issue)
	rev, err := tree.Inspect(ctx, t.BaselineSHA)
	if err != nil || rev.Branch != t.Branch || !tree.Advances(ctx, t.HeadSHA, rev.SHA) || !tree.Advances(ctx, t.SyncTarget, rev.SHA) {
		return "", "workspace"
	}
	allow := func(ctx context.Context) bool {
		r, err := d.revision(ctx, t)
		if err != nil || r.Merged || r.Closed {
			return false
		}
		current, why := d.refreshSyncEvidence(ctx, t, r)
		return why == "" && current == e && tree.Verify(ctx, t.Workspace, rev) == nil && d.compatible(ctx, t) && d.active(ctx, t)
	}
	if !allow(ctx) {
		return "", "sync_unverified"
	}
	push := d.pushSync
	if push == nil {
		push = d.pushCommit
	}
	if err := push(ctx, t, rev.SHA, allow); errors.Is(err, agent.ErrTerminationUnconfirmed) {
		return "", terminationUnconfirmed
	}
	return d.verifyRepair(ctx, t)
}
