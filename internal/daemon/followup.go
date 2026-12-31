package daemon

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/prompt"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
	"github.com/xiefenga/batonic/internal/workspace"
)

type followup struct {
	purpose, name, path string
	tree                workspace.Tree
	prior               *agent.Reference
	messages            prompt.Coding
	prepared            bool
	progress            *reviewProgress
	previousReview      int64
}

// Count prompts against the inputs available at dispatch. A completed prompt
// with new inputs starts a new pair. Only end_turn can reach the next check.
type reviewProgress struct {
	seen    platform.ReviewInputs
	turns   int
	resumed bool
}

func (p *reviewProgress) admit(inputs platform.ReviewInputs) bool {
	if p.seen.Merge(inputs) {
		p.turns = 0
	} else if p.resumed && p.turns == 0 || p.turns >= 2 {
		return false
	}
	p.turns++
	return true
}

func (d dispatcher) plan(ctx context.Context, t store.Task, action workflow.Action, failed bool) (followup, string) {
	if !d.compatible(ctx, t) {
		return followup{}, "configuration"
	}
	r := prompt.Revision{Repository: d.p.Repository, Issue: t.Issue, PullRequest: t.PullRequest, Branch: t.Branch, Target: t.Target, HeadSHA: t.HeadSHA, Round: t.RepairRounds + 1, CIFailed: failed}
	f := followup{tree: d.tree(t.Issue)}
	var err error
	var role agent.Role
	if action == workflow.Repair {
		role = agent.Coder
		f.name, f.purpose, f.path = d.cfg.Coding.Agent, "repair", t.Workspace
	} else {
		role = agent.Reviewer
		f.name, f.purpose = d.cfg.Review.Agent, "review"
		f.tree.Role = workspace.Review
		f.path, err = f.tree.ReviewPath(ctx, t.HeadSHA)
		if err != nil {
			return f, "workspace"
		}
	}
	if d.lab != nil {
		r.ProjectID = d.p.RepositoryID
		f.messages, err = prompt.GitLab(d.home, f.purpose, r)
	} else if action == workflow.Repair {
		f.messages, err = prompt.Repair(d.home, r)
	} else {
		f.messages, err = prompt.Review(d.home, r)
	}
	if err != nil || !d.messageMatches(t, f.purpose, f.messages) {
		return f, "configuration"
	}
	saved, err := d.db.Session(ctx, t, string(role))
	if err != nil {
		return f, "session"
	}
	if role == agent.Reviewer && d.cfg.Review.Session == "fresh" {
		return f, ""
	}
	if saved.ID == "" {
		if role == agent.Coder || t.ReviewSHA != "" {
			return f, "session"
		}
		return f, ""
	}
	if saved.Agent != f.name || saved.Workspace != f.path {
		return f, "session"
	}
	f.prior = &agent.Reference{Agent: f.name, Role: role, Workspace: f.path, ID: saved.ID, Options: saved.Options}
	return f, ""
}

func (d dispatcher) executeFollowup(ctx context.Context, t store.Task, action workflow.Action, failed bool) (store.Task, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	f, reason := d.plan(ctx, t, action, failed)
	if reason != "" {
		return d.transition(ctx, t, "Blocked", reason, "")
	}
	// A paused re-review may already have advanced its detached tree.
	// Only the recorded unused reservation can account for that advance.
	if action == workflow.Review && t.ReviewSHA != "" && t.ReviewSHA != t.HeadSHA && f.clean(ctx, t) {
		prior, err := d.db.Recovery(ctx, t)
		if err != nil || prior.Purpose != "unstarted_review" || prior.Baseline != t.HeadSHA || t.RunWorkspace != f.path || t.Agent != f.name {
			return store.Task{}, store.ErrStale
		}
		f.prepared = true
	}
	if !d.compatible(ctx, t) {
		return d.transition(ctx, t, "Blocked", "configuration", "")
	}
	active, err := d.observations.commit(func() (store.Task, error) { return d.db.BeginRun(ctx, t, f.purpose, f.name, f.path) })
	if err != nil {
		return store.Task{}, err
	}
	return d.finishFollowup(ctx, active, f)
}

func (d dispatcher) resumeReview(ctx context.Context, number, run int64, head string) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	t, err := d.db.Task(ctx, d.p.ID, number)
	if err != nil || t.RunID != run || t.Phase != "Blocked" || t.Paused || t.Cancelled || t.HeadSHA != head || !t.Reviewed || t.PullRequest <= 0 {
		return Result{}, store.ErrStale
	}
	fresh := d.lab != nil && t.Reason == "uncertain" && d.cfg.Review.Session == "fresh"
	stalled := t.Reason == store.ReviewStalled || t.Reason == store.MissingReview
	canResume := (stalled || t.Reason == "interrupted") && d.cfg.Review.Session == "resume"
	if !fresh && !canResume {
		return Result{}, store.ErrStale
	}
	f, why := d.plan(ctx, t, workflow.Review, false)
	if why != "" || f.path != t.RunWorkspace || !f.clean(ctx, t) || !d.authorized(ctx, t) {
		return Result{}, store.ErrStale
	}
	if fresh {
		if f.prior != nil || f.name != t.Agent {
			return Result{}, store.ErrStale
		}
		mr, err := d.lab.freshRevision(ctx, t)
		if err != nil {
			return Result{}, err
		}
		if !d.compatible(ctx, t) {
			return Result{}, store.ErrStale
		}
		active, err := d.db.FreshGitLabReview(ctx, t)
		if err != nil {
			return Result{}, err
		}
		d.lab.freshRun, d.lab.freshMR = active.RunID, mr
		next, err := d.finishFollowup(ctx, active, f)
		return result(next), err
	}
	proof, err := d.db.Recovery(ctx, t)
	if err != nil || !proof.Exited || proof.Role != "Reviewer" || !d.exactRun(ctx, t, proof) || f.prior == nil || f.prior.ID != t.SessionID {
		return Result{}, store.ErrStale
	}
	r, err := d.revision(ctx, t)
	if err != nil || strings.EqualFold(r.IssueState, "closed") || r.Merged || r.Closed || r.Conflict || r.BaseSHA != t.BaselineSHA || r.HeadSHA != head || r.Verdict != "" {
		return Result{}, store.ErrStale
	}
	if !d.compatible(ctx, t) {
		return Result{}, store.ErrStale
	}
	var active store.Task
	if stalled {
		var prior string
		var initialized bool
		prior, initialized, err = d.db.StalledInputs(ctx, t, string(r.ReviewInputs))
		if err != nil {
			return Result{}, err
		}
		if initialized {
			out := result(t)
			out.Reason = "review_baseline_recorded"
			return out, nil
		}
		seen := platform.ReviewInputs(prior)
		f.progress = &reviewProgress{seen: seen, resumed: true}
		if !seen.Merge(r.ReviewInputs) {
			return Result{}, store.ErrStale
		}
		if d.lab != nil && d.lab.retryMR <= 0 {
			return Result{}, store.ErrStale
		}
		active, err = d.db.ResumeStalledReview(ctx, t)
	} else {
		active, err = d.db.ResumeReview(ctx, t)
	}
	if err != nil {
		return Result{}, err
	}
	f.previousReview = t.RunID
	d.cfg.Execution.MaxTurns = 1
	f.messages.Initial = f.messages.Continue
	next, err := d.finishFollowup(ctx, active, f)
	return result(next), err
}

func (d dispatcher) finishFollowup(ctx context.Context, active store.Task, f followup) (store.Task, error) {
	received, reason := d.prepareFollowup(ctx, active, f)
	if f.purpose == "review" && f.progress == nil {
		f.progress = &reviewProgress{}
	}
	beforeLaunch := received || reason != ""
	var head string
	if received {
		head = active.HeadSHA
	}
	if !beforeLaunch {
		server, err := d.follow(ctx, active, f.purpose, f.path)
		if errors.Is(err, errLateVerdict) && f.previousReview > 0 {
			// GitLab checks the MR again before it can prepare an approval.
			// No process or write started. Revalidate the verdict and authority.
			beforeLaunch = true
			received, reason = d.beforeTurn(ctx, active, f)
			if received && d.compatible(ctx, active) {
				head = active.HeadSHA
			} else if reason == "" {
				reason = "uncertain"
			}
		} else if err != nil {
			failure := d.launchFailure(ctx, active, err, f.prior != nil)
			reason, beforeLaunch = failure.Reason, failure.BeforeLaunch
		} else {
			head, reason = d.runFollowup(ctx, &active, f, server)
		}
	}
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	launchReason := reason
	if interrupted(ctx, reason) {
		reason = "interrupted"
	}
	var final store.Task
	var err error
	if reason == "" && active.Turns == 0 && head == active.HeadSHA && f.previousReview > 0 {
		final, err = d.db.ObserveLateReview(finish, active, f.previousReview, beforeLaunch)
	} else if reason == store.ReviewStalled {
		final, err = d.db.StallReview(finish, active, string(f.progress.seen))
	} else {
		final, err = d.db.EndRun(finish, active, head, reason)
	}
	if errors.Is(err, store.ErrStale) && active.RunID > 0 {
		final, err = d.db.FinishStopped(finish, active, controlledReason(reason, launchReason, beforeLaunch), beforeLaunch)
	}
	if reason == terminationUnconfirmed {
		err = errors.Join(err, agent.ErrTerminationUnconfirmed)
	}
	return final, err
}

func (f followup) prepare(ctx context.Context, t store.Task) bool {
	rev := workspace.Revision{SHA: t.HeadSHA}
	if f.purpose == "repair" {
		rev.Branch = t.Branch
	} else if t.ReviewSHA != "" && t.ReviewSHA != t.HeadSHA {
		if err := f.tree.AdvanceReview(ctx, t.ReviewSHA, t.HeadSHA); err != nil {
			return false
		}
	}
	path, err := f.tree.Prepare(ctx, rev)
	return err == nil && path == f.path
}

func stopReason(err error) string {
	switch {
	case errors.Is(err, agent.ErrTerminationUnconfirmed):
		return terminationUnconfirmed
	case errors.Is(err, errReviewPreparation), errors.Is(err, gitlab.ErrPullRequestUncertain), errors.Is(err, github.ErrPullRequestUncertain), errors.Is(err, github.ErrReviewUncertain):
		return "uncertain"
	case errors.Is(err, errWorkspace):
		return "workspace"
	case errors.Is(err, errRevoked):
		return "authorization"
	case errors.Is(err, platform.ErrPermission):
		return "permission"
	case errors.Is(err, platform.ErrCredential), errors.Is(err, agent.ErrAuthentication):
		return "authentication"
	case errors.Is(err, agent.ErrPermission), errors.Is(err, agent.ErrOptions):
		return "permission"
	default:
		return "agent"
	}
}

func (d dispatcher) prepareFollowup(ctx context.Context, t store.Task, f followup) (bool, string) {
	var received bool
	if !d.compatible(ctx, t) {
		return false, "configuration"
	}
	if !f.prepared && !f.prepare(ctx, t) {
		return false, "workspace"
	}
	// Only a pre-prompt observation consumes inputs.
	f.progress = nil
	// A fresh GitLab review checks retained approval and the exact MR
	// in gitLabEnv before authorizing withdrawal.
	if d.lab == nil || d.lab.freshRun != t.RunID {
		var why string
		received, why = d.beforeTurn(ctx, t, f)
		if why != "" {
			return false, why
		}
	}
	if !d.compatible(ctx, t) {
		return false, "configuration"
	}
	if !d.active(ctx, t) {
		return false, "interrupted"
	}
	return received, ""
}

func (d dispatcher) runFollowup(ctx context.Context, t *store.Task, f followup, server coder) (head, reason string) {
	defer func() {
		if err := d.closeRun(ctx, *t, server, reason); err != nil {
			reason = closeReason(err)
		}
	}()
	save := func(ctx context.Context, ref agent.Reference) error {
		saved, err := d.db.SaveSession(ctx, *t, ref.ID, ref.Options)
		if err == nil {
			*t = saved
		}
		return err
	}
	ref, err := server.Open(ctx, f.prior, save)
	if err != nil {
		if (f.purpose == "repair" || !t.Reviewed) && t.SessionID == "" {
			return "", startupReason(err, true, f.prior != nil)
		}
		if f.prior != nil && stopReason(err) == "agent" {
			return "", "session"
		}
		return "", stopReason(err)
	}
	if f.prior != nil {
		if !sameSession(ref, *f.prior) {
			if f.purpose == "repair" {
				return "", "permission"
			}
			return "", "session"
		}
		if t.SessionID == "" && save(ctx, ref) != nil {
			// Only a persisted control on this reservation can explain a
			// failed save as an interruption rather than a binding failure.
			check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			now, err := d.db.Task(check, t.ProjectID, t.Issue)
			if err == nil && now.ID == t.ID && now.RunID == t.RunID && (now.Paused || now.Cancelled) && now.Reason == terminationUnconfirmed && now.SessionID == "" && now.Turns == 0 && (f.purpose == "repair" || !now.Reviewed) {
				return "", store.StartupResumeSession
			}
			if f.purpose == "repair" {
				return "", "permission"
			}
			return "", "session"
		}
	}
	defer d.clearActivity(t.ActivityID())
	for t.Turns < d.cfg.Execution.MaxTurns {
		d.waitForTurn(ctx, *t)
		if received, why := d.beforeTurn(ctx, *t, f); received {
			return t.HeadSHA, ""
		} else if why != "" {
			return "", why
		}
		if !d.compatible(ctx, *t) {
			return "", "configuration"
		}
		text := f.messages.Initial
		if t.Turns > 0 {
			text = f.messages.Continue
		}
		started, err := d.db.StartTurn(ctx, *t)
		if err != nil {
			return "", "interrupted"
		}
		*t = started
		turn, err := server.Prompt(ctx, text)
		if err != nil {
			return "", stopReason(err)
		}
		if turn.StopReason != "end_turn" {
			return "", "interrupted"
		}
		if f.purpose == "repair" {
			return d.verifyRepair(ctx, *t)
		}
		r, err := d.revision(ctx, *t)
		if triggerRevoked(r, err) {
			return "", "authorization"
		}
		if err != nil || r.Closed || r.Merged {
			return "", "uncertain"
		}
		if r.Conflict {
			return "", "merge_conflict"
		}
		if r.HeadSHA != t.HeadSHA {
			return "", "head_changed"
		}
		if r.BaseSHA != t.BaselineSHA {
			return "", "base_changed"
		}
		if !d.authorized(ctx, *t) {
			return "", "authorization"
		}
		if !f.clean(ctx, *t) {
			return "", "workspace"
		}
		switch r.Verdict {
		case "APPROVED", "CHANGES_REQUESTED":
			return t.HeadSHA, ""
		case "": // The next turn is allowed only after another observation.
		default:
			return "", "review_conflict"
		}
	}
	return "", store.ReviewStalled
}

func (f followup) clean(ctx context.Context, t store.Task) bool {
	rev := workspace.Revision{SHA: t.HeadSHA}
	if f.purpose == "repair" {
		rev.Branch = t.Branch
	}
	return f.tree.Verify(ctx, f.path, rev) == nil
}

// Revalidate external facts after session initialization, before any prompt
// can publish a review or spend a repair round.
func (d dispatcher) beforeTurn(ctx context.Context, t store.Task, f followup) (bool, string) {
	if ok, err := d.authority(ctx, t); !ok {
		if err != nil && ctx.Err() != nil {
			return false, "interrupted"
		}
		return false, "authorization"
	}
	r, err := d.revision(ctx, t)
	if triggerRevoked(r, err) {
		return false, "authorization"
	}
	if err != nil || r.Closed || r.Merged {
		return false, "uncertain"
	}
	if r.Conflict {
		return false, "merge_conflict"
	}
	if r.HeadSHA != t.HeadSHA {
		return false, "head_changed"
	}
	if r.BaseSHA != t.BaselineSHA {
		return false, "base_changed"
	}
	if f.purpose == "review" {
		if (t.Turns > 0 || f.previousReview > 0) && (r.Verdict == "APPROVED" || r.Verdict == "CHANGES_REQUESTED") && f.clean(ctx, t) {
			return true, ""
		}
		if r.Verdict != "" {
			return false, "review_conflict"
		}
	} else {
		if r.Verdict != "APPROVED" && r.Verdict != "CHANGES_REQUESTED" {
			return false, "review_missing"
		}
		var ciHead string
		if d.cfg.CI.Mode != "disabled" {
			ci, err := d.ci(ctx, t)
			ciHead = ci.HeadSHA
			if err != nil || ci.HeadSHA != t.HeadSHA {
				return false, "uncertain"
			}
			// A changed result blocks admission. Subsequent blocked polls skip CI.
			d.recordStatus(ctx, t, r, nil, &ci)
			if ci.State != t.CIState {
				return false, "uncertain"
			}
		}
		step := d.evaluate(t, r, ciHead, t.CIStarted == 0, true)
		if step.Action != workflow.Repair {
			if step.Reason != "" {
				return false, step.Reason
			}
			return false, "review_conflict"
		}
	}
	if !f.clean(ctx, t) {
		return false, "workspace"
	}
	if f.progress != nil && !f.progress.admit(r.ReviewInputs) {
		if t.Turns == 0 {
			return false, "uncertain"
		}
		return false, store.ReviewStalled
	}
	return false, ""
}

func (d dispatcher) verifyRepair(ctx context.Context, t store.Task) (string, string) {
	rev, err := d.tree(t.Issue).Inspect(ctx, t.BaselineSHA)
	if err != nil || rev.Branch != t.Branch || !d.tree(t.Issue).Advances(ctx, t.HeadSHA, rev.SHA) {
		return "", "repair_unverified"
	}
	t.HeadSHA = rev.SHA
	r, err := d.revision(ctx, t)
	if triggerRevoked(r, err) {
		return "", "authorization"
	}
	if err != nil || r.Merged || r.Closed || r.Conflict || r.HeadSHA != rev.SHA || r.BaseSHA != t.BaselineSHA {
		return "", "repair_unverified"
	}
	if !d.authorized(ctx, t) {
		return "", "authorization"
	}
	return rev.SHA, ""
}
