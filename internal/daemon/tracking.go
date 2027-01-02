package daemon

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

type tracking interface {
	VerifyTarget(context.Context, string, string, string, string, string) error
	ObservePullRequest(context.Context, string, int64, int64, int64, string, string) (platform.Revision, error)
	ObserveCI(context.Context, string, string, string) (platform.CI, error)
}

// Follow-up checks cannot requeue the running writer. Retry only the read
// within its existing deadline. Ordinary polls use scheduler backoff instead.
func (d dispatcher) revision(ctx context.Context, t store.Task) (platform.Revision, error) {
	for attempt := 0; ; attempt++ {
		r, err := d.readRevision(ctx, t)
		if strings.EqualFold(r.IssueState, "closed") || !errors.Is(err, github.ErrMergeabilityPending) || attempt >= d.cfg.Execution.MaxRetries {
			d.recordStatus(ctx, t, r, err, nil)
			return r, err
		}
		select {
		case <-ctx.Done():
			return platform.Revision{}, ctx.Err()
		case <-time.After(retryDelay(d.cfg.Execution.RetryInterval, attempt)):
		}
	}
}

func (d dispatcher) readRevision(ctx context.Context, t store.Task) (platform.Revision, error) {
	r, err := d.platformRevision(ctx, t)
	if !d.p.Local {
		return r, err
	}
	r.Verdict, r.ReviewObserved = "", false
	if err == nil && r.HeadSHA == t.HeadSHA && !r.Closed && !r.Merged {
		var refs string
		r.Verdict, refs, err = d.db.LocalReview(ctx, t)
		r.ReviewObserved = err == nil
		r.Evidence = platform.EvidenceDigest(r.Evidence, r.Verdict, refs)
	}
	return r, err
}
func (d dispatcher) platformRevision(ctx context.Context, t store.Task) (platform.Revision, error) {
	if d.lab != nil {
		return d.lab.revision(ctx, t)
	}
	previous, err := d.db.GitHubTarget(ctx, t)
	if err != nil {
		return platform.Revision{}, err
	}
	r, err := d.remote.ObservePullRequest(ctx, d.p.Repository, t.Issue, t.PullRequest, d.p.ReviewerID, t.Target, t.Branch)
	if err != nil || r.Closed {
		return r, err
	}
	// Later linkage or ancestry failures must not erase a confirmed closure.
	var partial platform.Revision
	if strings.EqualFold(r.IssueState, "closed") {
		partial.IssueState = r.IssueState
	}
	if r.HeadSHA != t.HeadSHA {
		if r.Merged {
			return partial, github.ErrReviewUncertain
		}
		return r, nil
	}
	if r.Merged {
		return r, nil
	}
	if err = d.remote.VerifyTarget(ctx, d.p.Repository, t.BaselineSHA, previous, r.BaseSHA, r.TargetSHA); err != nil {
		return partial, err
	}
	if t.Paused || r.TargetSHA != t.BaselineSHA || t.Phase == "RunningReview" || t.Phase == "Repairing" {
		pr, err := d.source.DiscoverPullRequest(ctx, d.p.Repository, t.Issue, t.Target, t.Branch, t.HeadSHA)
		if err != nil {
			return partial, err
		}
		if pr == nil || pr.Number != t.PullRequest || pr.HeadSHA != t.HeadSHA || pr.Branch != t.Branch || pr.Target != t.Target {
			return partial, github.ErrReviewUncertain
		}
		if previous != r.TargetSHA {
			if err = d.db.AdvanceGitHubTarget(ctx, t, previous, r.TargetSHA); err != nil {
				return partial, err
			}
		}
	}
	// Present the proven coding baseline to the shared workflow. The live
	// target remains available separately and never replaces the workspace SHA.
	r.BaseSHA = t.BaselineSHA
	return r, nil
}

func (d dispatcher) pollCI(ctx context.Context, t store.Task) (platform.CI, error) {
	if d.lab != nil {
		return d.lab.PollCI(ctx, labPull(t))
	}
	return d.ci(ctx, t)
}

func (d dispatcher) ci(ctx context.Context, t store.Task) (platform.CI, error) {
	if d.lab != nil {
		return d.lab.ObserveCI(ctx, labPull(t))
	}
	return d.remote.ObserveCI(ctx, d.p.Repository, t.HeadSHA, t.Target)
}

// Status is best effort. Projection failures must never affect dispatch.
func (d dispatcher) recordStatus(ctx context.Context, t store.Task, r platform.Revision, err error, ci *platform.CI) {
	if err != nil {
		// Only independently pinned findings may survive an incomplete read.
		if evidence, ok := github.IncompleteEvidence(err); ok {
			r = evidence
		} else if d.lab != nil && r.HeadSHA != "" && r.HeadSHA != t.HeadSHA {
			r = platform.Revision{HeadSHA: r.HeadSHA}
		} else if d.lab == nil || r.TargetSHA == "" {
			r = platform.Revision{}
		} else {
			r.Verdict, r.ReviewObserved = "", false
		}
	}
	if r.IssueTitle != "" {
		_ = d.db.SaveTitle(ctx, t.ProjectID, t.Issue, r.IssueTitle)
	}
	_, _ = d.observations.commit(func() (store.Task, error) {
		return t, d.db.ObserveStatus(ctx, t, d.p.ReviewerID, r, ci)
	})
}

func (d dispatcher) recheckCI(t store.Task) bool {
	return d.lab == nil && t.Phase == "Blocked" && t.Reason == "ci_infrastructure" && d.cfg.CI.Mode != "disabled"
}

// Retry reads only. A failed or ambiguous remote write is never replayed.
func (d dispatcher) observe(ctx context.Context, t store.Task, attempt int) (platform.Revision, platform.CI, error) {
	if err := ctx.Err(); err != nil {
		return platform.Revision{}, platform.CI{}, err
	}
	var ci platform.CI
	var ciErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		if d.cfg.CI.Mode != "disabled" {
			if t.Phase == "Repairing" {
				ci, ciErr = d.ci(ctx, t)
			} else {
				ci, ciErr = d.pollCI(ctx, t)
			}
		}
	}()
	r, err := d.readRevision(ctx, t)
	<-done
	if ciErr != nil {
		ci = platform.CI{}
		d.recordStatus(ctx, t, r, err, &ci)
	} else if d.cfg.CI.Mode == "disabled" {
		d.recordStatus(ctx, t, r, err, &platform.CI{HeadSHA: t.HeadSHA, State: "disabled"})
	} else {
		d.recordStatus(ctx, t, r, err, &ci)
	}
	// A reported CI outage is still a complete observation for a conflict.
	// Only failed reads need scheduler backoff before sync admission.
	if err == nil && (r.Merged || r.Closed || r.Conflict && ciErr == nil || strings.EqualFold(r.IssueState, "closed") || r.HeadSHA != t.HeadSHA || r.BaseSHA != t.BaselineSHA) {
		return r, ci, nil
	}
	if err != nil {
		// Concurrent failures share a budget. A denial takes priority and
		// the later provider deadline governs two temporary failures.
		if platform.Retryable(err) || errors.Is(err, github.ErrMergeabilityPending) {
			if ciErr != nil && (!platform.Retryable(ciErr) || platform.RetryAt(ciErr).After(platform.RetryAt(err))) {
				return r, ci, ciErr
			}
		}
		return r, ci, err
	}
	if ciErr != nil {
		if !platform.Retryable(ciErr) {
			return r, ci, ciErr
		}
		// A failed read is not evidence of a check. Preserve the discovery
		// clock during confirmation, startup refresh and pending dispatch.
		if t.Reason == "repair_limit" || t.Grant != "" {
			if attempt < d.cfg.Execution.MaxRetries {
				return r, ci, retryRead{"ci", ciErr}
			}
			return r, ci, ciErr
		}
		ci = platform.CI{HeadSHA: t.HeadSHA, State: "infrastructure"}
	}
	// Runner outages do not delay an independent first review.
	if !d.recheckCI(t) && ci.State == "infrastructure" && (r.Verdict != "" || t.Reviewed || ciErr != nil) && attempt < d.cfg.Execution.MaxRetries {
		return r, ci, retryRead{"ci", ciErr}
	}
	if errors.Is(ciErr, platform.ErrRateLimit) {
		return r, ci, ciErr
	}
	return r, ci, nil
}

func failureReason(err error) string {
	switch {
	case errors.Is(err, platform.ErrPermission):
		return "permission"
	case errors.Is(err, platform.ErrCredential):
		return "authentication"
	case errors.Is(err, platform.ErrRateLimit):
		return "rate_limit"
	case platform.Retryable(err):
		return "retry_exhausted"
	default:
		return "uncertain"
	}
}

func (d dispatcher) authorized(ctx context.Context, t store.Task) bool {
	ok, err := d.authority(ctx, t)
	return ok && err == nil
}

func (d dispatcher) authority(ctx context.Context, t store.Task) (bool, error) {
	i, err := d.source.RecheckIssue(ctx, d.p.Repository, t.Issue, d.labels())
	if err == nil && i.Incomplete {
		return false, platform.ErrTransient
	}
	if err == nil && i.Number == t.Issue {
		_ = d.db.SaveTitle(ctx, t.ProjectID, t.Issue, i.Title)
	}
	if err != nil || !i.Eligible || i.Number != t.Issue || t.CoderID != d.p.CoderID || strings.HasPrefix(t.IssueDigest, "id:") && t.IssueDigest != issueDigest(i) {
		return false, err
	}
	def, err := d.source.DefaultBranch(ctx, d.p.Repository)
	if err != nil {
		return false, err
	}
	target, err := targetBranch(i.Body, def)
	if err != nil || target != t.Target {
		return false, platform.ErrTargetChanged
	}
	return true, nil
}

// Use the same current CI policy and persisted discovery clock for polling
// and for repair admission, including explicit startup retries.
func (d dispatcher) evaluate(t store.Task, r platform.Revision, ciHead string, first, authorized bool) workflow.Decision {
	elapsed := time.Since(time.Unix(t.CIStarted, 0))
	facts := workflow.Evaluation{Head: t.HeadSHA, ObservedHead: r.HeadSHA, Base: t.BaselineSHA, ObservedBase: r.BaseSHA,
		Authorized: authorized, Conflict: r.Conflict, Verdict: r.Verdict, Reviewed: t.Reviewed, Mode: d.cfg.CI.Mode, CI: t.CIState, CIHead: ciHead,
		AbsenceConfirmed: !first && elapsed >= min(30*time.Second, d.cfg.CI.Timeout/2), TimedOut: elapsed >= d.cfg.CI.Timeout,
		Rounds: t.RepairRounds, MaxRounds: d.cfg.Repair.MaxRounds}
	return facts.Decide()
}

func triggerRevoked(r platform.Revision, err error) bool {
	return strings.EqualFold(r.IssueState, "closed") || errors.Is(err, platform.ErrTriggerRevoked)
}

// Persist confirmed revocation even when the observation deadline expires.
func (d dispatcher) blockAuthorization(ctx context.Context, t store.Task, state string) (Result, error) {
	if t.Phase == "Blocked" && t.Reason != "uncertain" && t.Reason != "merge_conflict" && !d.recheckCI(t) {
		return result(t), nil
	}
	return d.blockObservation(ctx, t, "authorization", state)
}

func (d dispatcher) blockObservation(ctx context.Context, t store.Task, reason, state string) (Result, error) {
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	next, err := d.db.Transition(finish, t, "Blocked", reason, state)
	return result(next), err
}

func (d dispatcher) transition(ctx context.Context, t store.Task, phase, reason, state string) (store.Task, error) {
	return d.observations.commit(func() (store.Task, error) { return d.db.Transition(ctx, t, phase, reason, state) })
}

func formalVerdict(r platform.Revision) bool {
	return r.Verdict == "APPROVED" || r.Verdict == "CHANGES_REQUESTED"
}

func (d dispatcher) track(ctx context.Context, t store.Task, attempt int) (Result, error) {
	if t.Paused || t.Cancelled {
		return result(t), nil
	}
	observed := t
	refresh := t.Phase == "Blocked" && (t.Reason == "repair_limit" || t.Grant != "")
	if refresh {
		observed.Phase = "Repairing"
	}
	r, ci, err := d.observe(ctx, observed, attempt)
	if err != nil && (refresh || t.Grant != "") && !triggerRevoked(r, err) && grantCIChanged(t, ci) {
		// Commit discovery and retire incompatible authorization before
		// scheduling another read against the resulting task version.
		next, e := d.offerRepair(ctx, t, "", ci.State)
		if e != nil {
			return Result{}, e
		}
		if attempt < d.cfg.Execution.MaxRetries {
			var read retryRead
			switch {
			case errors.As(err, &read):
			case errors.Is(err, github.ErrMergeabilityPending):
				read = retryRead{"mergeability", err}
			case platform.Retryable(err):
				read = retryRead{"revision", err}
			default:
				return result(next), nil
			}
			return Result{}, grantRetry{read, next}
		}
		return result(next), nil
	}
	if refresh && !r.Merged {
		if err != nil {
			var retry retryRead
			if errors.As(err, &retry) {
				return Result{}, retry
			}
			if platform.Retryable(err) && attempt < d.cfg.Execution.MaxRetries {
				return Result{}, retryRead{"revision", err}
			}
			if t.Grant != "" && !triggerRevoked(r, err) {
				return result(t), nil
			}
			ci = platform.CI{}
		}
		digest := ""
		if err == nil {
			allowed, authErr := d.authority(ctx, t)
			if authErr != nil {
				return d.grantTriggerFailure(ctx, t, r, ci, authErr, attempt)
			}
			if allowed && d.compatible(ctx, t) {
				digest = d.repairSnapshot(t, r, ci)
			}
		}
		if t.Grant != "" && digest == t.Grant {
			return result(t), nil
		}
		next, e := d.offerRepair(ctx, t, digest, ci.State)
		return result(next), e
	}
	// A complete terminal observation can settle the PR. An uncertain
	// block must also survive a later reopening of both issue and PR.
	if triggerRevoked(r, err) && (err != nil || !r.Merged && (!r.Closed || t.Phase == "Blocked" || ctx.Err() != nil)) {
		return d.blockAuthorization(ctx, t, r.IssueState)
	}
	var read retryRead
	retryCI := errors.As(err, &read)
	// GitLab verifies the linked MR and live target before looking up
	// review receipts or approvals. A failed supplemental read cannot
	// defer a confirmed write stop until a potentially clean retry.
	if err != nil && !retryCI && d.lab != nil && r.Conflict && r.HeadSHA == t.HeadSHA && r.TargetSHA != "" && t.Phase != "Blocked" {
		return d.blockObservation(ctx, t, "merge_conflict", r.IssueState)
	}
	if errors.Is(err, github.ErrMergeabilityPending) {
		if t.Phase != "Blocked" && attempt < d.cfg.Execution.MaxRetries {
			return Result{}, retryRead{"mergeability", err}
		}
		// Keep the current observation queued for a later poll. No verdict or CI
		// from this incomplete snapshot may authorize a writer.
		return result(t), nil
	}

	if retryCI && r.Conflict {
		if t.Phase == "Blocked" && t.Reason != "merge_conflict" {
			return result(t), nil
		}
		return Result{}, read
	}
	stage := "revision"
	var allowed bool
	if (err == nil || retryCI) && !r.Merged && !r.Closed && (t.Phase != "Blocked" || d.recheckCI(t)) && r.HeadSHA == t.HeadSHA && r.BaseSHA == t.BaselineSHA && !r.Conflict {
		stage = "trigger"
		allowed, err = d.authority(ctx, t)
		if errors.Is(err, platform.ErrTargetChanged) {
			b, e := d.transition(ctx, t, "Blocked", "base_changed", r.IssueState)
			return result(b), e
		}
		if err != nil && t.Grant != "" && !retryCI && platform.Retryable(err) {
			return d.grantTriggerFailure(ctx, t, r, ci, err, attempt)
		}
		if err == nil && !allowed {
			return d.blockAuthorization(ctx, t, r.IssueState)
		}
	}
	// A trigger denial stops dispatch. If both reads are retryable, the
	// next observation repeats both and must respect the later deadline.
	if retryCI && (err == nil || platform.Retryable(err) && platform.RetryAt(read.cause).After(platform.RetryAt(err))) {
		return Result{}, read
	}
	if (t.Phase != "Blocked" || d.queueRun != nil) && platform.Retryable(err) && attempt < d.cfg.Execution.MaxRetries {
		return Result{}, retryRead{stage, err}
	}
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	if err != nil {
		if t.Phase == "Blocked" || t.Grant != "" && platform.Retryable(err) {
			return result(t), nil
		}
		b, e := d.transition(ctx, t, "Blocked", failureReason(err), "")
		return result(b), e
	}
	if r.HeadSHA != t.HeadSHA && (t.Phase != "Blocked" || d.recheckCI(t) && !r.Closed && r.HeadSHA != "") {
		b, e := d.transition(ctx, t, "Blocked", "head_changed", r.IssueState)
		return result(b), e
	}
	if d.lab == nil && t.Phase == "Blocked" && t.Reason == "uncertain" && !r.Conflict && !r.Merged && !r.Closed &&
		r.HeadSHA == t.HeadSHA && r.TargetSHA != t.BaselineSHA && r.Verdict == "" && t.ReviewSHA == "" && t.RepairRounds == 0 {
		return d.recoverFirstReview(ctx, t, r.TargetSHA)
	}
	if t.Phase == "Blocked" && t.Reason == "review_missing" && formalVerdict(r) && !r.Conflict && !r.Merged && !r.Closed &&
		r.HeadSHA == t.HeadSHA && r.BaseSHA == t.BaselineSHA && d.compatible(ctx, t) && d.authorized(ctx, t) {
		next, e := d.db.AcceptLateReview(ctx, t)
		if !errors.Is(e, store.ErrStale) {
			return result(next), e
		}
	}
	if !r.Merged && !r.Closed && r.Conflict && (t.Phase != "Blocked" || t.Reason == "merge_conflict") {
		return d.syncConflict(ctx, t, r, ci, attempt)
	}
	if d.recheckCI(t) && !r.Merged && !r.Closed && r.HeadSHA == t.HeadSHA && r.BaseSHA == t.BaselineSHA {
		if r.Conflict {
			b, e := d.transition(ctx, t, "Blocked", "merge_conflict", r.IssueState)
			return result(b), e
		}
		if allowed && ci.HeadSHA == t.HeadSHA && (ci.State == "passed" || ci.State == "failed") {
			t, err = d.transition(ctx, t, "Reviewing", "", r.IssueState)
			if err != nil {
				return Result{}, err
			}
		}
	}
	if r.Merged || r.Closed || t.Phase == "Blocked" {
		return d.terminal(ctx, t, r)
	}
	first := t.CIStarted == 0
	if d.cfg.CI.Mode != "disabled" && ci.HeadSHA == t.HeadSHA {
		t, err = d.observations.commit(func() (store.Task, error) { return d.db.ObserveCI(ctx, t, ci.State) })
		if err != nil {
			return Result{}, err
		}
	}
	step := d.evaluate(t, r, ci.HeadSHA, first, allowed)
	var next store.Task
	if t.Grant != "" || step.Reason == "repair_limit" {
		digest := d.repairSnapshot(t, r, ci)
		if digest == "" || digest != t.Grant {
			next, err = d.offerRepair(ctx, t, digest, ci.State)
			return result(next), err
		}
		step.Action = workflow.Repair
	}
	switch step.Action {
	case workflow.Review, workflow.Repair:
		if t.Phase == "AwaitingMerge" {
			t, err = d.transition(ctx, t, "Reviewing", "", r.IssueState)
			if err != nil {
				return Result{}, err
			}
		}
		if d.queueRun != nil {
			d.queueRun(t)
			return result(t), nil
		}
		next, err = d.executeFollowup(ctx, t, step.Action, ci.State == "failed")
	case workflow.AwaitMerge:
		next, err = d.transition(ctx, t, "AwaitingMerge", "", r.IssueState)
	case workflow.Wait:
		next, err = d.transition(ctx, t, "Reviewing", "", r.IssueState)
	default:
		next, err = d.transition(ctx, t, "Blocked", step.Reason, r.IssueState)
	}
	if err != nil {
		return result(next), err
	}
	// A completed review may already have changed the visible verdict.
	if step.Action == workflow.Review && next.Phase == "Reviewing" {
		current, e := d.revision(ctx, next)
		if triggerRevoked(current, e) && (e != nil || !current.Merged) {
			return d.blockAuthorization(ctx, next, current.IssueState)
		}
		if e == nil && current.HeadSHA == next.HeadSHA && current.BaseSHA == next.BaselineSHA {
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
	// Transition to Done clears the block. A merge confirms the remote
	// outcome but cannot establish that local processes have exited.
	unreaped := t.Reason == terminationUnconfirmed
	var err error
	switch {
	case r.Merged && r.HeadSHA == t.HeadSHA:
		t, err = d.db.Transition(ctx, t, "Done", "", r.IssueState)
	case r.Closed && (t.Phase != "Blocked" || d.lab == nil && t.Reason == "ci_infrastructure"):
		t, err = d.db.Transition(ctx, t, "Blocked", "closed_unmerged", r.IssueState)
	}
	if err != nil {
		return Result{}, err
	}
	out := result(t)
	out.IssueState = r.IssueState
	out.OpenThreads = r.OpenThreads
	if r.Merged && t.Phase == "Done" {
		if unreaped {
			out.Cleanup = "worktrees retained (process termination unconfirmed)"
		} else if !d.compatible(ctx, t) {
			out.Cleanup = "worktrees retained (configuration changed)"
		} else if r.MergedByType == "User" {
			out.Cleanup = d.cleanup(ctx, t, r)
		} else {
			out.Cleanup = "worktrees retained (merging user could not be verified)"
		}
	}
	return out, nil
}
