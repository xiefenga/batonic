package daemon

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
	"github.com/xiefenga/batonic/internal/workspace"
)

// Normal completion requires the original supervisor to reap the tree.
// Restart probes run separately under the polling lock.
func (d dispatcher) closeRun(ctx context.Context, t store.Task, server coder, reason string) error {
	err := server.Close()
	// Do not publish a standalone exit proof before persisting a permission
	// block. A crash in that gap would let recovery advance a stopped turn.
	refresh := t.SyncTarget != "" && t.Turns == 0 && reason == "merge_conflict"
	if workflow.WriteStopped(reason) && !refresh && (err == nil || errors.Is(err, errEnvironmentCleanup)) {
		// Seal authorization loss before certifying exit, including during
		// a pause. The helper may already have recorded the same denial.
		if reason == "authorization" && err == nil {
			check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if d.db.RevokeRun(check, t) == nil {
				return d.confirmExit(ctx, t, reason)
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	return d.confirmExit(ctx, t, reason)
}

// Start owns cleanup until it hands off a live server. Only a positive
// supervisor result can replace the normal closeRun path.
func (d dispatcher) launchFailure(ctx context.Context, t store.Task, err error, restoring bool) store.Outcome {
	if errors.Is(err, errFetchVerification) {
		return store.Outcome{Reason: codingFailure(err), BeforeLaunch: true}
	}
	stopped := errors.Is(err, agent.ErrInitializationStopped) && !errors.Is(err, agent.ErrTerminationUnconfirmed)
	reason := startupReason(err, false, restoring)
	if t.Phase == "Coding" && restoring || t.Phase == "RunningReview" && t.Reviewed || t.Phase == "Repairing" && !stopped {
		reason = stopReason(err)
	}
	if reason == store.StartupFetch {
		var failure agent.FetchFailure
		category := "local"
		if errors.As(err, &failure) {
			category = failure.Category()
		} else if !errors.Is(err, agent.ErrFetchNotStarted) {
			return blocked(terminationUnconfirmed)
		}
		outcome := blocked(reason)
		outcome.FetchCategory = category
		if category == "transport" && ctx.Err() == nil {
			outcome.FetchProviderUntil = providerUntil(err)
			outcome.FetchDue = d.fetchDeadline(t.FetchAttempt, err)
		}
		return outcome
	}
	if stopped && d.confirmExit(ctx, t, reason) != nil {
		return blocked(terminationUnconfirmed)
	}
	// GitLab review needs separate evidence that preparation did not
	// attempt to withdraw an approval. GitHub setup makes no such writes.
	safeSetup := d.p.Local || d.lab == nil || t.Phase == "Coding" || t.Phase == "Repairing" ||
		d.lab.run == t.RunID && d.lab.review.PreparedReadOnly()
	unused := (errors.Is(err, errBeforeLaunch) || safeSetup && errors.Is(err, agent.ErrNotStarted)) && !stopped && !errors.Is(err, errBaselineFetch) && stopReason(err) == "agent"
	return store.Outcome{Reason: reason, BeforeLaunch: unused}
}

func (d dispatcher) confirmExit(ctx context.Context, t store.Task, reason string) error {
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if store.StartupFailure(reason) && reason != store.StartupFetch && t.SessionID == "" && t.Turns == 0 {
		return d.db.ConfirmStartupExit(finish, t, reason)
	}
	return d.db.ConfirmExit(finish, t)
}

// The scheduler reserves the task key before reloading this snapshot. A
// recovery pass observes only. A subsequent pass can dispatch verified work.
func (d dispatcher) pollTask(ctx context.Context, t store.Task, attempt int) (Result, error) {
	if t.Paused || t.Cancelled {
		return result(t), nil
	}
	if t.Phase == "Blocked" && t.Reason == store.StartupFetch {
		if t.FetchDue == 0 || d.fetchTime().UnixNano() < t.FetchProviderUntil || t.RetryStep != "fetch" && d.fetchTime().UnixMilli() < t.FetchDue {
			return result(t), nil
		}
		if t.FetchAttempt >= d.cfg.Execution.MaxRetries {
			stopped, err := d.db.UpdateFetchRetry(ctx, t, t.FetchAttempt, 0, t.FetchProviderUntil)
			return result(stopped), err
		}
		if d.queueRun != nil {
			// Live polling only queues the due snapshot. The worker reloads
			// it and verifies eligibility after acquiring execution capacity.
			d.queueRun(t)
			return result(t), nil
		}
		r := Resume{Run: t.RunID, Version: t.Version, SHA: t.BaselineSHA, Coding: true}
		next, err := d.retryStartup(ctx, t.Issue, r, attempt)
		if platform.Retryable(err) && ctx.Err() == nil {
			attempt := t.FetchAttempt + 1
			saved, err := d.db.UpdateFetchRetry(ctx, t, attempt, d.fetchDeadline(attempt, err), providerUntil(err))
			return result(saved), err
		}
		if errors.Is(err, store.ErrStale) && ctx.Err() == nil {
			stopped, err := d.db.UpdateFetchRetry(ctx, t, t.FetchAttempt, 0, t.FetchProviderUntil)
			return result(stopped), err
		}
		return next, err
	}
	if t.Pending {
		i, err := d.pendingIssue(ctx, t)
		if err != nil {
			return d.pendingFailure(ctx, t, err, attempt)
		}
		return d.pending(ctx, i, t, attempt)
	}
	switch t.Phase {
	case "Coding", "RunningReview", "Repairing", "Blocked":
		r, err := d.db.Recovery(ctx, t)
		if err != nil {
			return Result{}, err
		}
		if t.Phase == "Blocked" && t.Turns == 0 && r.Purpose == "resume_coding" && t.PullRequest == 0 && t.CanConfirmPublication() {
			return d.recheck(ctx, nil, t)
		}
		if t.Phase != "Blocked" || r.Observed || r.Uncertain || t.Reason == terminationUnconfirmed {
			return d.reconcile(ctx, t, r)
		}
	}
	return d.track(ctx, t, attempt)
}

func interruptedPublication(t store.Task, run store.Recovery) bool {
	return run.Purpose == "resume_coding" && t.Reason == "interrupted" && t.PullRequest == 0 && t.HeadSHA != ""
}

// Inspect both role bindings independently of the network. Repeat the local
// checks after observation because an unconfirmed process may still be writing.
func (d dispatcher) inspectRun(ctx context.Context, t store.Task, r store.Recovery) (workspace.Revision, bool) {
	tree := d.tree(t.Issue)
	path, err := tree.CodingPath(ctx, t.BaselineSHA)
	if err != nil || path != t.Workspace {
		return workspace.Revision{}, false
	}
	local, err := tree.Inspect(ctx, t.BaselineSHA)
	if err != nil {
		return local, false
	}
	if r.Role == "Reviewer" {
		tree.Role = workspace.Review
		return local, local.Branch == t.Branch && local.SHA == t.HeadSHA &&
			tree.Verify(ctx, t.RunWorkspace, workspace.Revision{SHA: t.HeadSHA}) == nil
	}
	if t.Workspace != t.RunWorkspace || local.Branch == "" || local.Branch == t.Target || t.Branch != "" && t.Branch != local.Branch {
		return local, false
	}
	if r.UpdatesBranch() {
		return local, (t.HeadSHA == r.Baseline || t.HeadSHA == local.SHA) && tree.Advances(ctx, r.Baseline, local.SHA) && (t.SyncTarget == "" || tree.Advances(ctx, t.SyncTarget, local.SHA))
	}
	if interruptedPublication(t, r) {
		return local, d.validContinuation(ctx, t, local) && tree.Advances(ctx, t.BaselineSHA, local.SHA)
	}
	return local, (t.HeadSHA == "" || t.HeadSHA == local.SHA) && tree.Advances(ctx, t.BaselineSHA, local.SHA)
}

func (d dispatcher) exactRun(ctx context.Context, t store.Task, r store.Recovery) bool {
	// A reserved continuation inherits the already charged repair even if
	// its supervisor exited before the first prompt. Never extend this to
	// an unstarted original repair or an uncertified writer.
	continued := r.Exited && r.Purpose == "resume_repair" && r.Baseline == t.HeadSHA
	return (t.Turns > 0 || continued) && d.exactBinding(ctx, t, r)
}

// Observation may confirm a previous prompt even if the continuation never ran a turn.
func (d dispatcher) exactBinding(ctx context.Context, t store.Task, r store.Recovery) bool {
	saved, err := d.db.Session(ctx, t, r.Role)
	if err != nil || t.SessionID == "" || saved.ID != t.SessionID || saved.Agent != t.Agent || saved.Workspace != t.RunWorkspace || !maps.Equal(saved.Options, t.Options) || r.PullRequest != t.PullRequest {
		return false
	}
	switch r.Purpose {
	case "implementation", "retry_coding", "resume_coding":
		return r.Role == "Coder" && t.Agent == d.cfg.Coding.Agent && r.Baseline == t.BaselineSHA
	case "sync":
		return r.Role == "Coder" && t.Agent == d.cfg.Coding.Agent && t.SyncTarget != "" && t.PullRequest > 0
	case "repair", "retry_repair", "resume_repair":
		return r.Role == "Coder" && t.Agent == d.cfg.Coding.Agent && t.RepairRounds > 0 && t.PullRequest > 0
	case "review", "fresh_review", "resume_review", "retry_review", "retry_fresh_review":
		return r.Role == "Reviewer" && t.Agent == d.cfg.Review.Agent && t.Reviewed && r.Baseline == t.HeadSHA && t.PullRequest > 0
	}
	return false
}

// A push without a linked change is evidence to retain, never permission
// to repeat the prompt or create a pull request.
func (d dispatcher) recoverHead(ctx context.Context, t store.Task, r store.Recovery, local workspace.Revision, clean bool) (store.Task, error) {
	if t.PullRequest > 0 {
		if clean && r.UpdatesBranch() {
			t.HeadSHA = local.SHA
		}
		return t, nil
	}
	if !clean {
		local = workspace.Revision{}
	}
	pr, err := d.source.RecoverPullRequest(ctx, d.p.Repository, t.Issue, t.Target, local.Branch, local.SHA)
	if !clean || errors.Is(err, platform.ErrTriggerRevoked) {
		return t, err
	}
	if err == nil && pr != nil && pr.Number > 0 && pr.Branch == local.Branch && pr.HeadSHA == local.SHA && pr.Target == t.Target {
		t.PullRequest, t.Branch, t.HeadSHA = pr.Number, local.Branch, local.SHA
	} else if remote, e := d.source.BranchSHA(ctx, d.p.Repository, local.Branch); e == nil {
		if remote == local.SHA {
			t.Branch, t.HeadSHA = local.Branch, local.SHA
		}
		return t, errors.Join(err, d.db.RecordPublicationEffect(ctx, t))
	}
	return t, err
}

func (d dispatcher) reconcile(ctx context.Context, t store.Task, run store.Recovery) (Result, error) {
	if id := t.ActivityID(); d.activities != nil && id != "" {
		d.activities.Store(id, func() runActivity { return recovering })
		defer d.clearActivity(id)
	}
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	if !d.registered(ctx) || t.CoderID != d.p.CoderID {
		return Result{}, store.ErrStale
	}
	local, clean := d.inspectRun(ctx, t, run)
	exact := d.exactRun(ctx, t, run)
	var authorized bool
	var authErr error
	if t.PullRequest == 0 {
		_, authErr = d.publication(ctx, t, nil)
		if errors.Is(authErr, platform.ErrTriggerRevoked) {
			authErr = nil
		} else {
			authorized = authErr == nil
		}
	} else {
		authorized, authErr = d.authority(ctx, t)
	}
	expected, discoveryErr := d.recoverHead(ctx, t, run, local, clean)
	o := store.Observation{Outcome: blocked("uncertain")}
	var rev platform.Revision
	matched := false
	revoked := errors.Is(discoveryErr, platform.ErrTriggerRevoked)
	closed := errors.Is(discoveryErr, platform.ErrIssueClosed)
	if expected.PullRequest > 0 {
		// Read saved GitLab receipts without entering the live approval path.
		expected.Phase = "Reviewing"
		var err error
		rev, err = d.revision(ctx, expected)
		// Validated issue state survives incomplete revision and fallback reads.
		revoked = revoked || triggerRevoked(rev, err)
		closed = closed || strings.EqualFold(rev.IssueState, "closed")
		matched = err == nil && rev.HeadSHA == expected.HeadSHA
		// A local repair may never have reached the platform. GitHub can
		// return the saved head and GitLab rejects the mismatched candidate.
		// Only a confirmed merge can settle the run at the saved head.
		if !matched && run.UpdatesBranch() && expected.HeadSHA != t.HeadSHA {
			saved := t
			saved.Phase = "Reviewing"
			prior, e := d.revision(ctx, saved)
			revoked = revoked || triggerRevoked(prior, e)
			closed = closed || strings.EqualFold(prior.IssueState, "closed")
			if e == nil && prior.Merged && !prior.Closed && prior.HeadSHA == saved.HeadSHA {
				expected, rev, matched = saved, prior, true
			}
		}
		if matched {
			o.IssueState, o.Verdict = rev.IssueState, rev.Verdict
			if d.cfg.CI.Mode != "disabled" && !rev.Merged && !rev.Closed {
				if ci, e := d.ci(ctx, expected); e == nil && ci.HeadSHA == expected.HeadSHA {
					o.CI, o.CIDetail = ci.State, ci.Detail
					o.Passed, o.Total, o.HasFailure = ci.Passed, ci.Total, ci.HasFailure
				}
			}
		}
	}
	after, ok := d.inspectRun(ctx, t, run)
	clean = clean && ok && after == local
	linked := store.Outcome{PullRequest: expected.PullRequest, Branch: expected.Branch, HeadSHA: expected.HeadSHA}
	switch {
	case matched && rev.Merged && !rev.Closed && t.PullRequest > 0:
		o.Merged = true
		if clean && exact {
			o.Outcome = linked
		}
	case matched && rev.Merged && !rev.Closed && exact && clean:
		o.Merged, o.Outcome = true, linked
	case workflow.WriteStopped(t.Reason):
		o.Reason = t.Reason
	case (authErr == nil && !authorized) || revoked:
		if closed {
			o.IssueState = "closed"
		}
		o.Reason = "authorization"
	case !exact:
		o.Reason = "session"
	case !clean:
		o.Reason = "workspace"
	case authErr != nil:
		o.Reason = codingFailure(authErr)
		// Both inspections verified the same descendant of the reserved commit.
		// Keep that local head when a transient read replaces the interruption
		// diagnostic. Only a subsequent observation can confirm publication.
		if platform.Retryable(authErr) && run.Exited && interruptedPublication(t, run) && local.SHA != t.HeadSHA {
			o.Branch, o.HeadSHA = local.Branch, local.SHA
		}
	case expected.PullRequest == 0:
		o.Branch, o.HeadSHA = expected.Branch, expected.HeadSHA
	case matched && rev.Closed:
		o.Reason = "closed_unmerged"
	case matched && rev.Conflict:
		o.Reason = "merge_conflict"
	case matched && rev.BaseSHA != t.BaselineSHA:
		o.Reason = "base_changed"
	case matched:
		if run.Role != "Reviewer" || rev.Verdict == "APPROVED" || rev.Verdict == "CHANGES_REQUESTED" || rev.Verdict == "LOCAL_PASS" || rev.Verdict == "LOCAL_CHANGES" {
			o.Outcome = linked
		}
	}
	if o.HeadSHA == "" && expected.HeadSHA != t.HeadSHA {
		o.CI, o.Verdict = "", ""
	}
	if o.Reason == "uncertain" && (t.Reason == "review_submission_limit" || t.Reason == "review_submission_uncertain") {
		o.Reason = t.Reason
	}
	// With no verified effect, keep the exact interrupted session eligible
	// for explicit resume. Resume rechecks authorization, trees and platform.
	if t.Reason == "interrupted" && (o.Reason == "uncertain" || o.Reason == "workspace" || run.IsRepair() && o.Reason == "merge_conflict") && (o.HeadSHA == "" || interruptedPublication(t, run) && expected.PullRequest == 0) && !o.Merged {
		o.Reason = "interrupted"
	}
	policy := d.observations
	if o.Reason == "authorization" {
		// A confirmed revocation survives a reload just as it survives cancellation.
		policy = nil
		finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		ctx = finish
	}
	next, err := policy.commit(func() (store.Task, error) { return d.db.Reconcile(ctx, t, run, o) })
	if err != nil {
		return Result{}, err
	}
	out := result(next)
	out.Verdict, out.CI, out.IssueState = o.Verdict, o.CI, o.IssueState
	if o.Merged && !run.Exited {
		out.Cleanup = "worktrees retained (process termination unconfirmed)"
	} else if o.Merged {
		out.Cleanup = "worktrees retained after interrupted run"
	}
	return out, nil
}

// A failed read before the first review can leave a verified implementation
// blocked. Restore observation only. The next poll must make a fresh decision.
func (d dispatcher) recoverFirstReview(ctx context.Context, t store.Task, tip string) (Result, error) {
	run, err := d.db.Recovery(ctx, t)
	if err != nil {
		return Result{}, err
	}
	if !run.Exited || (run.Purpose != "implementation" && run.Purpose != "retry_coding") || !d.exactRun(ctx, t, run) || !d.registered(ctx) {
		return result(t), nil
	}
	allowed, err := d.authority(ctx, t)
	if err == nil && !allowed {
		return d.blockAuthorization(ctx, t, "")
	}
	if !allowed {
		// An incomplete authorization read leaves the existing block in place.
		return result(t), nil
	}
	if _, ok := d.inspectRun(ctx, t, run); !ok {
		return result(t), nil
	}
	next, err := d.observations.commit(func() (store.Task, error) { return d.db.RecoverGitHubReview(ctx, t, tip) })
	if errors.Is(err, store.ErrStale) {
		return result(t), nil
	}
	return result(next), err
}

// Refresh the same authorization at admission and after queueing.
func (d dispatcher) pendingIssue(ctx context.Context, t store.Task) (platform.Issue, error) {
	if !t.Pending || t.Phase != "Pending" || !d.registered(ctx) {
		return platform.Issue{}, store.ErrStale
	}
	i, err := d.source.RecheckIssue(ctx, d.p.Repository, t.Issue, d.labels())
	if err != nil {
		return platform.Issue{}, err
	}
	if i.Incomplete {
		return platform.Issue{}, platform.ErrTransient
	}
	if i.Number == t.Issue {
		_ = d.db.SaveTitle(ctx, t.ProjectID, t.Issue, i.Title)
	}
	if !i.Eligible || i.Number != t.Issue || t.CoderID != d.p.CoderID {
		return platform.Issue{}, platform.ErrTriggerRevoked
	}
	return i, nil
}

func (d dispatcher) pendingFailure(ctx context.Context, t store.Task, err error, attempt int) (Result, error) {
	if errors.Is(err, store.ErrStale) {
		return Result{}, err
	}
	if platform.Retryable(err) && attempt < d.cfg.Execution.MaxRetries {
		return Result{}, retryRead{"trigger", err}
	}
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	reason := failureReason(err)
	if errors.Is(err, platform.ErrTriggerRevoked) {
		reason = "authorization"
	}
	return d.finishCoding(ctx, t, blocked(reason))
}

func (d dispatcher) fetchTime() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d dispatcher) fetchDeadline(attempt int, cause error) int64 {
	if attempt >= d.cfg.Execution.MaxRetries {
		return 0
	}
	now := d.fetchTime()
	return now.Add(d.readDelay(now, attempt, cause)).UnixMilli()
}
