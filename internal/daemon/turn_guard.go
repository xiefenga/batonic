package daemon

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

var errRevoked = errors.New("run authorization revoked")

// Limit GitHub write credentials and GitLab proxy writes to the exact
// reserved prompt, including when an installation token is cached.
type turnGuard struct {
	coder
	d       dispatcher
	run     store.Task
	turn    atomic.Pointer[store.Task]
	revoked atomic.Bool
}

func (g *turnGuard) Prompt(ctx context.Context, text string) (agent.Turn, error) {
	t, err := g.d.db.Task(ctx, g.run.ProjectID, g.run.Issue)
	if err != nil {
		return agent.Turn{}, err
	}
	if !g.d.compatible(ctx, t) {
		return agent.Turn{}, errRevoked
	}
	if t.RunID != g.run.RunID || t.Phase != g.run.Phase || t.HeadSHA != g.run.HeadSHA || t.Turns == 0 || t.Revoked || g.revoked.Load() || t.Paused || t.Cancelled {
		return agent.Turn{}, store.ErrStale
	}
	g.turn.Store(&t)
	// Sample the admitted prompt and the checks that follow it through one
	// entry. Cancellation and revocation invalidate both immediately.
	if activities := g.d.activities; activities != nil {
		if id := t.ActivityID(); id != "" {
			activities.Store(id, func() runActivity {
				if ctx.Err() != nil || g.revoked.Load() {
					return inactive
				}
				if g.turn.Load() == &t {
					return prompting
				}
				return verifying
			})
		}
	}
	turn, err := g.coder.Prompt(ctx, text)
	g.turn.Store(nil)
	if ctx.Err() == nil && !g.revoked.Load() && !g.d.compatible(ctx, t) {
		g.deny(ctx, nil)
	}
	if g.revoked.Load() {
		return turn, errors.Join(err, errRevoked)
	}
	return turn, err
}

func (g *turnGuard) allowToken(ctx context.Context) bool {
	t := g.turn.Load()
	d := g.d
	if t == nil || !d.active(ctx, *t) {
		return false
	}
	if g.revoked.Load() {
		return false
	}
	if !d.compatible(ctx, *t) {
		return g.deny(ctx, ctx.Err())
	}
	var tip string
	if t.PullRequest == 0 {
		base, err := d.source.BranchSHA(ctx, d.p.Repository, t.Target)
		if err != nil {
			return g.deny(ctx, err)
		}
		if base != t.BaselineSHA {
			return false
		}
	} else {
		r, err := g.revision(ctx, *t)
		// Validated trigger loss survives failures in subsequent PR or MR reads.
		if triggerRevoked(r, err) {
			return g.deny(ctx, nil)
		}
		if err != nil {
			return g.deny(ctx, err)
		}
		if r.Merged || r.Closed || r.Conflict || r.BaseSHA != t.BaselineSHA || t.Phase == "RunningReview" && r.Verdict != "" {
			return false
		}
		tip = r.TargetSHA
	}
	// Check the trigger after any wait for mergeability.
	ok, err := d.authority(ctx, *t)
	if !ok {
		return g.deny(ctx, err)
	}
	if d.lab == nil && t.PullRequest != 0 {
		current, err := d.db.GitHubTarget(ctx, *t)
		if err != nil || current != tip {
			return false
		}
	}
	if !d.compatible(ctx, *t) {
		return g.deny(ctx, ctx.Err())
	}
	return !g.revoked.Load() && d.active(ctx, *t) && g.turn.Load() == t
}

// Persist revocation even if the helper disconnects. The in-memory guard
// also fails closed if the database becomes unavailable.
func (g *turnGuard) deny(ctx context.Context, err error) bool {
	// Incomplete reads deny only the request. A verified permission or
	// credential failure, or an ineligible issue, stops the entire run.
	if err != nil && !errors.Is(err, platform.ErrPermission) && !errors.Is(err, platform.ErrCredential) {
		return false
	}
	g.revoked.Store(true)
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = g.d.db.RevokeRun(finish, g.run)
	return false
}

func (g *turnGuard) revision(ctx context.Context, t store.Task) (platform.Revision, error) {
	d := g.d
	var r platform.Revision
	var err error
	if d.lab != nil {
		// Avoid entering the live approval session from its own write guard.
		p := labPull(t)
		if t.Phase == "Repairing" {
			p.HeadSHA, err = d.source.BranchSHA(ctx, d.p.Repository, t.Branch)
			if err != nil {
				return r, err
			}
		}
		r, _, err = d.lab.Revision(ctx, p, t.Issue, d.p.ReviewerID)
	} else {
		r, err = d.revision(ctx, t)
	}
	if err != nil || r.HeadSHA == t.HeadSHA || r.Closed || r.Merged || r.Conflict || strings.EqualFold(r.IssueState, "closed") {
		return r, err
	}
	// A repair may reply after pushing its own clean descendant.
	if t.Phase != "Repairing" {
		return r, store.ErrStale
	}
	tree := d.tree(t.Issue)
	local, err := tree.Inspect(ctx, t.BaselineSHA)
	if err != nil || local.Branch != t.Branch || local.SHA != r.HeadSHA || !tree.Advances(ctx, t.HeadSHA, local.SHA) {
		return r, store.ErrStale
	}
	if d.lab == nil {
		// The first read skipped target verification because the head moved.
		t.HeadSHA = local.SHA
		r, err = d.revision(ctx, t)
		if err == nil && r.HeadSHA != local.SHA {
			return r, store.ErrStale
		}
	}
	return r, err
}
