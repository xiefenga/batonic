package daemon

import (
	"context"
	"sync/atomic"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/store"
)

// Both gh and Git askpass receive write-capable tokens. Limit issuance to
// the exact reserved prompt, including when the installation token is cached.
type githubFollowup struct {
	coder
	d    dispatcher
	run  store.Task
	turn atomic.Pointer[store.Task]
}

func (g *githubFollowup) Prompt(ctx context.Context, text string) (agent.Turn, error) {
	t, err := g.d.db.Task(ctx, g.run.ProjectID, g.run.Issue)
	if err != nil {
		return agent.Turn{}, err
	}
	if t.RunID != g.run.RunID || t.Phase != g.run.Phase || t.HeadSHA != g.run.HeadSHA || t.Turns == 0 || t.Paused || t.Cancelled {
		return agent.Turn{}, store.ErrStale
	}
	g.turn.Store(&t)
	defer g.turn.Store(nil)
	return g.coder.Prompt(ctx, text)
}

func (g *githubFollowup) allowToken(ctx context.Context) bool {
	t := g.turn.Load()
	d := g.d
	if t == nil || !d.active(ctx, *t) {
		return false
	}
	expected := *t
	r, err := d.revision(ctx, expected)
	if err != nil || r.Merged || r.Closed {
		return false
	}
	if r.HeadSHA != t.HeadSHA {
		// After a repair push, the Coder still needs to reply to findings.
		// Accept only the same clean local descendant verified for repair completion.
		if t.Phase != "Repairing" {
			return false
		}
		tree := d.tree(t.Issue)
		local, err := tree.Inspect(ctx, t.BaselineSHA)
		if err != nil || local.Branch != t.Branch || local.SHA != r.HeadSHA || !tree.Advances(ctx, t.HeadSHA, local.SHA) {
			return false
		}
		expected.HeadSHA = local.SHA
		r, err = d.revision(ctx, expected)
		if err != nil || r.Merged || r.Closed || r.HeadSHA != expected.HeadSHA {
			return false
		}
	}
	if t.Phase == "RunningReview" && r.Verdict != "" {
		return false
	}
	// Mergeability retries may have waited. Check authorization after that
	// wait and reject a tip superseded by another helper in this prompt.
	if !d.registered(ctx) || !d.authorized(ctx, *t) {
		return false
	}
	tip, err := d.db.GitHubTarget(ctx, *t)
	return err == nil && tip == r.TargetSHA && r.BaseSHA == t.BaselineSHA && d.active(ctx, *t) && g.turn.Load() == t
}
