package daemon

import (
	"context"
	"errors"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/prompt"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

type coder interface {
	Open(context.Context, *agent.Reference, func(context.Context, agent.Reference) error) (agent.Reference, error)
	Prompt(context.Context, string) (agent.Turn, error)
	Close() error
}

func blocked(reason string) store.Outcome { return store.Outcome{Reason: reason} }

func (d dispatcher) implement(ctx context.Context, i github.Issue, t *store.Task) (out store.Outcome) {
	repo := d.p.Repository
	def, err := d.github.DefaultBranch(ctx, repo)
	if err != nil {
		return blocked("uncertain")
	}
	target, err := targetBranch(i.Body, def)
	if err != nil {
		return blocked("configuration")
	}
	baseline, err := d.github.BranchSHA(ctx, repo, target)
	if err != nil {
		return blocked("uncertain")
	}
	messages, err := prompt.Load(d.home, repo, i.Number, target)
	if err != nil {
		return blocked("configuration")
	}
	tree := d.tree(i.Number)
	path, err := tree.CodingPath(ctx, baseline)
	if err != nil {
		return blocked("workspace")
	}
	if t.CoderID != d.p.Coder.BotID {
		return blocked("authorization")
	}
	next, err := d.db.Begin(ctx, *t, d.cfg.Coding.Agent, path, baseline, target)
	if err != nil {
		return blocked("interrupted")
	}
	*t = next
	if !d.current(ctx, i, *t) {
		return blocked("authorization")
	}
	if pr, err := d.github.DiscoverPullRequest(ctx, repo, i.Number, target, "", ""); err != nil || pr != nil {
		return blocked("ambiguous")
	}
	server, err := d.start(ctx, *t)
	if err != nil {
		return blocked("agent")
	}
	defer func() {
		if server.Close() != nil {
			out = blocked("interrupted")
		}
	}()
	_, err = server.Open(ctx, nil, func(ctx context.Context, ref agent.Reference) error {
		saved, err := d.db.SaveSession(ctx, *t, ref.ID, ref.Options)
		if err == nil {
			*t = saved
		}
		return err
	})
	if err != nil {
		return blocked("agent")
	}
	var turnErr error
	for {
		rev, inspectErr := tree.Inspect(ctx, baseline)
		branch, sha := rev.Branch, rev.SHA
		if branch == "" || inspectErr != nil {
			branch, sha = "", ""
		}
		pr, lookupErr := d.github.DiscoverPullRequest(ctx, repo, i.Number, target, branch, sha)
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
			turnErr = err
			if turn.StopReason != "end_turn" && err == nil {
				turnErr = errors.New("interrupted ACP turn")
			}
		default:
			return store.Outcome{Reason: decision.Reason, Branch: branch, HeadSHA: sha}
		}
	}
}
