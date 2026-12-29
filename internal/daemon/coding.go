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

func (d dispatcher) implement(ctx context.Context, i platform.Issue, t *store.Task) (out store.Outcome) {
	repo := d.p.Repository
	def, err := d.source.DefaultBranch(ctx, repo)
	if err != nil {
		return blocked("uncertain")
	}
	target, err := targetBranch(i.Body, def)
	if err != nil {
		return blocked("configuration")
	}
	baseline, err := d.source.BranchSHA(ctx, repo, target)
	if err != nil {
		return blocked("uncertain")
	}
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
	next, err := d.db.Begin(ctx, *t, d.cfg.Coding.Agent, path, baseline, target)
	if err != nil {
		return blocked("interrupted")
	}
	*t = next
	if !d.current(ctx, i, *t) {
		return store.Outcome{Reason: "authorization", BeforeLaunch: true}
	}
	if pr, err := d.source.DiscoverPullRequest(ctx, repo, i.Number, target, "", ""); err != nil || pr != nil {
		return store.Outcome{Reason: "ambiguous", BeforeLaunch: true}
	}
	return d.code(ctx, i, t, messages, nil)
}

func (d dispatcher) resumeCoding(ctx context.Context, number, run int64, baseline string) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	t, err := d.db.Task(ctx, d.p.ID, number)
	if err != nil || t.RunID != run || t.BaselineSHA != baseline || t.CoderID != d.p.CoderID || t.Agent != d.cfg.Coding.Agent || t.Phase != "Blocked" || t.Reason != "interrupted" || t.PullRequest != 0 || t.Paused || t.Cancelled {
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
	final, err := d.db.Finish(finish, active, outcome)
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
	var turnErr error
	for {
		rev, inspectErr := tree.Inspect(ctx, baseline)
		branch, sha := rev.Branch, rev.SHA
		if branch == "" || inspectErr != nil {
			branch, sha = "", ""
		}
		pr, lookupErr := d.source.DiscoverPullRequest(ctx, repo, i.Number, target, branch, sha)
		if inspectErr != nil {
			return blocked("workspace")
		}
		if turnErr != nil {
			return blocked("agent")
		}
		authorized := d.current(ctx, i, *t)
		// The process remains alive during the network checks. Do not use
		// the earlier observation if a tool moved HEAD in the meantime.
		if after, err := tree.Inspect(ctx, baseline); err != nil || after != rev {
			return blocked("workspace")
		}
		facts := workflow.Coding{
			Authorized: authorized, Stopped: ctx.Err() != nil || t.Paused || t.Cancelled,
			Ambiguous: lookupErr != nil, Verified: pr != nil,
			SafeToContinue: rev.Branch == "" && rev.SHA == baseline,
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
			text := messages.Initial
			if t.Turns > 0 {
				text = messages.Continue
			}
			started, err := d.db.StartTurn(ctx, *t)
			if err != nil {
				return blocked("interrupted")
			}
			*t = started
			turn, err := server.Prompt(ctx, text)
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
