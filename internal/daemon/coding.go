package daemon

import (
	"context"
	"errors"
	"maps"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/prompt"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

type coder interface {
	Open(context.Context, *agent.Reference, func(context.Context, agent.Reference) error) (agent.Reference, error)
	Prompt(context.Context, string) (agent.Turn, error)
	Close() error
}

func (d dispatcher) codingPrompt(number int64, target string) (prompt.Coding, error) {
	if d.lab != nil {
		return prompt.GitLab(d.home, "coding", prompt.Revision{ProjectID: d.p.RepositoryID, Repository: d.p.Repository, Issue: number, Target: target})
	}
	return prompt.Load(d.home, d.p.Repository, number, target)
}

func blocked(reason string) store.Outcome { return store.Outcome{Reason: reason} }

// Retry only before Begin. The scheduler reloads the same pending claim
// and rechecks the trigger before another attempt.
func (d dispatcher) pending(ctx context.Context, i platform.Issue, t store.Task, attempt int) (Result, error) {
	// Live screening uses the same recoverable dependency waits as manual
	// polling. Only an admitted worker needs the coding baseline.
	if d.queueRun != nil {
		if r, err := d.screenIssue(ctx, i, &t, attempt); err != nil || r.Phase != "" {
			return r, err
		}
		d.queueRun(t)
		return result(t), nil
	}
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	target, err := d.codingTarget(ctx, i)
	var baseline string
	if err == nil {
		reason, lookupErr := d.dependencyWait(ctx, i, target)
		if platform.Retryable(lookupErr) && attempt < d.cfg.Execution.MaxRetries {
			return Result{}, retryRead{"dependencies", lookupErr}
		}
		if lookupErr != nil {
			return d.pendingFailure(ctx, t, lookupErr, attempt)
		}
		if reason != "" {
			return d.waitFor(ctx, t, reason)
		}
		baseline, err = d.source.BranchSHA(ctx, d.p.Repository, target)
	}
	if err != nil {
		if platform.Retryable(err) && attempt < d.cfg.Execution.MaxRetries {
			return Result{}, retryRead{"baseline", err}
		}
		reason := failureReason(err)
		if errors.Is(err, errTarget) {
			reason = "configuration"
		}
		return d.finishCoding(ctx, t, blocked(reason))
	}
	out := d.beginCoding(ctx, i, &t, target, baseline)
	return d.finishCoding(ctx, t, out)
}

var errTarget = errors.New("invalid target directive")

func (d dispatcher) codingTarget(ctx context.Context, i platform.Issue) (string, error) {
	def, err := d.source.DefaultBranch(ctx, d.p.Repository)
	if err != nil {
		return "", err
	}
	target, err := targetBranch(i.Body, def)
	if err != nil {
		return "", errTarget
	}
	return target, nil
}

func (d dispatcher) beginCoding(ctx context.Context, i platform.Issue, t *store.Task, target, baseline string) store.Outcome {
	if t.SettingsDigest == "" && t.Pending && t.RunID == 0 {
		versions, err := prompt.Versions(d.home, d.lab != nil)
		if err != nil {
			return blocked("configuration")
		}
		t.SettingsDigest = d.settingsDigest(versions)
	}
	if !d.compatible(ctx, *t) {
		return blocked("configuration")
	}
	repo := d.p.Repository
	messages, err := d.codingPrompt(i.Number, target)
	if err != nil {
		return blocked("configuration")
	}
	tree := d.tree(i.Number)
	path, err := tree.CodingPath(ctx, baseline)
	if err != nil {
		return blocked("workspace")
	}
	if t.CoderID != d.p.CoderID {
		return blocked("authorization")
	}
	if t.Target != "" && t.Target != target {
		return blocked("base_changed")
	}
	if t.IssueDigest != "" && t.IssueDigest != issueDigest(i) {
		return blocked("authorization")
	}
	t.IssueDigest = issueDigest(i)
	next, err := d.observations.commit(func() (store.Task, error) { return d.db.Begin(ctx, *t, d.cfg.Coding.Agent, path, baseline, target) })
	if err != nil {
		return blocked("interrupted")
	}
	*t = next
	if ok, err := d.checkCurrent(ctx, i, *t); !ok {
		if err != nil && ctx.Err() != nil {
			return store.Outcome{Reason: "interrupted", BeforeLaunch: true}
		}
		var wait dependencyHold
		if errors.As(err, &wait) {
			return store.Outcome{Reason: string(wait), BeforeLaunch: true}
		}
		return store.Outcome{Reason: codingFailure(err), BeforeLaunch: true}
	}
	if pr, err := d.source.DiscoverPullRequest(ctx, repo, i.Number, target, "", ""); err != nil || pr != nil {
		return store.Outcome{Reason: "ambiguous", BeforeLaunch: true}
	}
	return d.code(ctx, i, t, messages, nil)
}

func (d dispatcher) resumeCoding(ctx context.Context, number, run int64, baseline string) (Result, error) {
	t, err := d.db.Task(ctx, d.p.ID, number)
	if err != nil || t.RunID != run || t.BaselineSHA != baseline {
		return Result{}, store.ErrStale
	}
	return d.resumeCodingTask(ctx, t)
}

func (d dispatcher) resumeCodingTask(ctx context.Context, t store.Task) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	number, baseline := t.Issue, t.BaselineSHA
	if t.CoderID != d.p.CoderID || t.Agent != d.cfg.Coding.Agent || t.Phase != "Blocked" || t.Reason != "interrupted" || t.PullRequest != 0 || t.Paused || t.Cancelled {
		return Result{}, store.ErrStale
	}
	tree := d.tree(number)
	path, err := tree.CodingPath(ctx, baseline)
	if err != nil || path != t.Workspace {
		return Result{}, store.ErrStale
	}
	rev, err := tree.Inspect(ctx, baseline)
	if err != nil || rev.Branch != "" || rev.SHA != baseline {
		return Result{}, store.ErrStale
	}
	i, err := d.source.RecheckIssue(ctx, d.p.Repository, number, d.labels())
	if err != nil || i.Number != number || !i.Eligible || !d.current(ctx, i, t) {
		return Result{}, store.ErrStale
	}
	pr, err := d.source.DiscoverPullRequest(ctx, d.p.Repository, number, t.Target, "", "")
	if err != nil || pr != nil {
		return Result{}, store.ErrStale
	}
	messages, err := d.codingPrompt(number, t.Target)
	if err != nil {
		return Result{}, err
	}
	ref := agent.Reference{Agent: t.Agent, Role: agent.Coder, Workspace: path, ID: t.SessionID, Options: t.Options}
	if !d.compatible(ctx, t) || !d.messageMatches(t, "coding", messages) {
		return Result{}, store.ErrStale
	}
	t.IssueDigest = issueDigest(i)
	active, err := d.db.ResumeCoding(ctx, t)
	if err != nil {
		return Result{}, err
	}
	d.cfg.Execution.MaxTurns = 1
	messages.Initial = messages.Continue
	outcome := d.code(ctx, i, &active, messages, &ref)
	return d.finishCoding(ctx, active, outcome)
}

const terminationUnconfirmed = "termination_unconfirmed"

// Persist a non-resumable block even when cancellation triggered shutdown.
// Preserve the cleanup signal independently of any database failure.
func (d dispatcher) finishCoding(ctx context.Context, active store.Task, outcome store.Outcome) (Result, error) {
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	beforeLaunch := outcome.BeforeLaunch
	launchReason := outcome.Reason
	if interrupted(ctx, outcome.Reason) {
		outcome = blocked("interrupted")
	}
	// Pending observations can be rediscovered. A reserved run must
	// always record its outcome, even if its original policy expired.
	policy := d.observations
	if active.RunID != 0 {
		policy = nil
	}
	final, err := policy.commit(func() (store.Task, error) { return d.db.Finish(finish, active, outcome) })
	if errors.Is(err, store.ErrStale) && active.RunID > 0 {
		final, err = d.db.FinishStopped(finish, active, controlledReason(outcome.Reason, launchReason, beforeLaunch), beforeLaunch)
	}
	if outcome.Reason == terminationUnconfirmed {
		err = errors.Join(err, agent.ErrTerminationUnconfirmed)
	}
	return result(final), err
}

func (d dispatcher) code(ctx context.Context, i platform.Issue, t *store.Task, messages prompt.Coding, prior *agent.Reference) (out store.Outcome) {
	repo, target, baseline := d.p.Repository, t.Target, t.BaselineSHA
	tree := d.tree(i.Number)
	if !d.compatible(ctx, *t) || !d.messageMatches(*t, "coding", messages) {
		return store.Outcome{Reason: "configuration", BeforeLaunch: true}
	}
	if !d.active(ctx, *t) {
		return store.Outcome{Reason: "interrupted", BeforeLaunch: true}
	}
	server, err := d.start(ctx, *t)
	if err != nil {
		return d.launchFailure(ctx, *t, err, prior != nil)
	}
	defer func() {
		if err := d.closeRun(ctx, *t, server, out.Reason); err != nil {
			out = blocked(closeReason(err))
		}
	}()
	ref, err := server.Open(ctx, prior, func(ctx context.Context, ref agent.Reference) error {
		saved, err := d.db.SaveSession(ctx, *t, ref.ID, ref.Options)
		if err == nil {
			*t = saved
		}
		return err
	})
	if err != nil {
		if prior == nil && t.SessionID == "" {
			return blocked(startupReason(err, true, false))
		}
		return blocked(stopReason(err))
	}
	if prior != nil && !sameSession(ref, *prior) {
		return blocked("agent")
	}
	defer d.clearActivity(t.ActivityID())
	var turnErr error
	for {
		rev, inspectErr := tree.Inspect(ctx, baseline)
		branch, sha := rev.Branch, rev.SHA
		if branch == "" || inspectErr != nil {
			branch, sha = "", ""
		}
		resuming := t.HeadSHA != "" && t.Turns == 0
		discover := d.source.DiscoverPullRequest
		if resuming {
			discover = d.source.RecoverPullRequest
		}
		pr, lookupErr := discover(ctx, repo, i.Number, target, branch, sha)
		if errors.Is(lookupErr, platform.ErrTriggerRevoked) {
			return blocked("authorization")
		}
		if inspectErr != nil || !d.validContinuation(ctx, *t, rev) {
			return blocked("workspace")
		}
		authorized, authErr := d.checkCurrent(ctx, i, *t)
		if !authorized {
			var wait dependencyHold
			if errors.As(authErr, &wait) {
				// The session is already open. Only explicit session recovery
				// may continue after the dependency clears.
				return blocked("interrupted")
			}
			return store.Outcome{Reason: codingFailure(authErr), Branch: branch, HeadSHA: sha}
		}
		if turnErr != nil && pr == nil {
			return store.Outcome{Reason: "agent", Branch: branch, HeadSHA: sha}
		}
		if pr == nil && branch != "" && t.Turns > 0 {
			if _, e := d.source.BranchSHA(ctx, repo, branch); e == nil {
				if err := d.db.RecordPublicationEffect(ctx, *t); err != nil {
					return blocked("ambiguous")
				}
			}
		}
		if resuming {
			remote, err := d.source.BranchSHA(ctx, repo, branch)
			// A change can become visible while the saved session opens.
			// Re-read discovery if the branch appeared after the first read.
			if err == nil && remote == sha && pr == nil && lookupErr == nil {
				pr, lookupErr = d.source.DiscoverPullRequest(ctx, repo, i.Number, target, branch, sha)
			}
			if errors.Is(lookupErr, platform.ErrTriggerRevoked) {
				return blocked("authorization")
			}
			if lookupErr != nil || pr == nil && !errors.Is(err, platform.ErrBranchMissing) ||
				pr != nil && (err != nil || remote != sha || pr.Number <= 0 || pr.HeadSHA != sha || pr.Branch != branch || pr.Target != target) {
				return store.Outcome{Reason: "ambiguous", Branch: branch, HeadSHA: sha}
			}
		}
		// The process remains alive during the network checks. Do not use
		// the earlier observation if a tool moved HEAD in the meantime.
		if after, err := tree.Inspect(ctx, baseline); err != nil || after != rev {
			return blocked("workspace")
		}
		if resuming && pr != nil {
			if !d.active(ctx, *t) || !d.compatible(ctx, *t) {
				return blocked("interrupted")
			}
			return store.Outcome{PullRequest: pr.Number, Branch: branch, HeadSHA: sha}
		}
		facts := workflow.Coding{
			Authorized: authorized, Stopped: ctx.Err() != nil || t.Paused || t.Cancelled,
			Ambiguous: lookupErr != nil, Verified: pr != nil,
			SafeToContinue: resuming || rev.Branch == "" && rev.SHA == baseline,
			Turns:          t.Turns, Limit: d.cfg.Execution.MaxTurns,
		}
		decision := facts.Decide()
		switch decision.Action {
		case workflow.Review:
			if pr == nil || pr.Branch != rev.Branch || pr.Target != target || pr.HeadSHA != rev.SHA || rev.SHA == baseline || rev.Branch == target {
				return blocked("ambiguous")
			}
			return store.Outcome{PullRequest: pr.Number, Branch: pr.Branch, HeadSHA: pr.HeadSHA}
		case workflow.Prompt:
			d.waitForTurn(ctx, *t)
			if !d.compatible(ctx, *t) {
				return blocked("configuration")
			}
			text := messages.Initial
			if t.Turns > 0 {
				text = messages.Continue
			}
			if resuming {
				tip, err := d.db.GitHubTarget(ctx, *t)
				if err != nil {
					return blocked("uncertain")
				}
				text += "\nPreserve the current unpublished branch and commit. Check for late remote writes first and stop if any exist. Fetch and verify the selected target at " + tip + ". Keep compatible commits unchanged. If there are conflicts, merge that verified tip into this branch, resolve them and retest before publishing. Never reset, force push, duplicate a push or open a duplicate change."
			}
			started, instruction, err := d.db.ReserveTurn(ctx, *t)
			if err != nil {
				return blocked("interrupted")
			}
			*t = started
			turn, err := d.promptTurn(ctx, server, text, instruction)
			// A request for human intervention takes precedence over tree
			// inspection and any change already published by this turn.
			if err != nil {
				if reason := stopReason(err); reason != "agent" {
					return blocked(reason)
				}
			}
			turnErr = err
			if turn.StopReason != "end_turn" && err == nil {
				turnErr = errors.New("interrupted ACP turn")
			}
		default:
			return store.Outcome{Reason: decision.Reason, Branch: branch, HeadSHA: sha}
		}
	}
}

func sameSession(a, b agent.Reference) bool {
	return a.ID == b.ID && a.Workspace == b.Workspace && a.Agent == b.Agent &&
		a.Role == b.Role && maps.Equal(a.Options, b.Options)
}
