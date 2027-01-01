package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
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
	d             dispatcher
	run           store.Task
	turn          atomic.Pointer[store.Task]
	revoked       atomic.Bool
	discussionMu  sync.Mutex
	blocker       *store.Task
	pendingNote   bool
	notes         map[[32]byte]bool
	publicationMu sync.Mutex
	publishedHead string
	resumeTarget  string
	stopped       bool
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
		var err error
		tip, err = d.publication(ctx, *t, nil)
		if errors.Is(err, platform.ErrTriggerRevoked) {
			return g.deny(ctx, nil)
		}
		if err != nil {
			return g.deny(ctx, err)
		}
		tree := d.tree(t.Issue)
		rev, err := tree.Inspect(ctx, t.BaselineSHA)
		if err != nil || t.RunWorkspace != t.Workspace || tree.Verify(ctx, t.Workspace, rev) != nil || rev.Branch == t.Target ||
			(rev.Branch == "" && rev.SHA != t.BaselineSHA) ||
			(rev.SHA != t.BaselineSHA && !tree.Advances(ctx, t.BaselineSHA, rev.SHA)) || !d.validContinuation(ctx, *t, rev) {
			return false
		}
		if t.HeadSHA != "" {
			g.publicationMu.Lock()
			defer g.publicationMu.Unlock()
			if g.stopped {
				return false
			}
			pr, err := d.source.RecoverPullRequest(ctx, d.p.Repository, t.Issue, t.Target, rev.Branch, rev.SHA)
			if errors.Is(err, platform.ErrTriggerRevoked) {
				return g.deny(ctx, nil)
			}
			if err != nil {
				return g.deny(ctx, err)
			}
			if pr != nil {
				g.rememberRemote(ctx, *t, pr.HeadSHA)
				g.stopped = true
				return false
			}
			remote, err := d.source.BranchSHA(ctx, d.p.Repository, rev.Branch)
			if err != nil && !errors.Is(err, platform.ErrBranchMissing) {
				return g.deny(ctx, err)
			}
			// The Coder still needs to open the change after its own push.
			if err == nil {
				g.rememberRemote(ctx, *t, remote)
			}
			if g.stopped || g.publishedHead != "" && (err != nil || remote != rev.SHA || g.publishedHead != remote) {
				g.stopped = true
				return false
			}
			if after, err := tree.Inspect(ctx, t.BaselineSHA); err != nil || after != rev {
				return false
			}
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
		if g.resumeTarget != "" {
			if r.TargetSHA != g.resumeTarget {
				return false
			}
			if r.Conflict {
				// The remote can still report a conflict until the resolved merge
				// is pushed. Require a clean descendant of both pinned commits.
				tree := d.tree(t.Issue)
				local, e := tree.Inspect(ctx, t.BaselineSHA)
				if e != nil || local.Branch != t.Branch || r.HeadSHA != t.HeadSHA ||
					!tree.Advances(ctx, t.HeadSHA, local.SHA) || !tree.Advances(ctx, g.resumeTarget, local.SHA) ||
					!d.repairRefs(ctx, *t, g.resumeTarget) {
					return false
				}
				r.Conflict = false
			}
		}
		if r.Merged || r.Closed || r.Conflict || r.BaseSHA != t.BaselineSHA || t.Phase == "RunningReview" && r.Verdict != "" {
			return false
		}
		tip = r.TargetSHA
	}
	// Check the trigger after any wait for mergeability.
	if t.PullRequest != 0 {
		ok, err := d.authority(ctx, *t)
		if !ok {
			return g.deny(ctx, err)
		}
	}
	if d.lab == nil || t.PullRequest == 0 {
		current, err := d.db.GitHubTarget(ctx, *t)
		if err != nil || current != tip {
			return false
		}
	}
	if !d.compatible(ctx, *t) {
		return g.deny(ctx, ctx.Err())
	}
	if d.db.RecordWriteAccess(ctx, *t) != nil {
		return false
	}
	return !g.revoked.Load() && d.active(ctx, *t) && g.turn.Load() == t
}

// Called under publicationMu. Retain the first remote observation across
// helper disconnects and fail closed even if its durable marker fails.
func (g *turnGuard) rememberRemote(ctx context.Context, t store.Task, sha string) {
	if g.publishedHead != "" {
		return
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	g.publishedHead = sha
	if sha == "" || g.d.db.RecordPublicationEffect(finish, t) != nil {
		g.stopped = true
	}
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
		r, _, err = d.lab.pinnedRevision(ctx, t, p, d.p.ReviewerID)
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

// beginSubmission pins both phases of credential release to the same turn.
// A slow request cannot borrow the authority of the following prompt.
func (g *turnGuard) beginSubmission(ctx context.Context) func(context.Context) bool {
	t := g.turn.Load()
	if t == nil || g.revoked.Load() || t.Phase != "RunningReview" || g.d.db.RecordSubmission(ctx, *t, g.d.p.ReviewerID, false) != nil {
		return nil
	}
	return func(request context.Context) bool {
		return g.turn.Load() == t && !g.revoked.Load() && g.d.db.RecordSubmission(request, *t, g.d.p.ReviewerID, true) == nil && g.turn.Load() == t && !g.revoked.Load()
	}
}

// A confirmed blocker keeps the durable approval fence. Only this live
// prompt can add distinct notes behind it. A missing callback leaves the
// request pending and prevents another handoff, including after restart.
func (g *turnGuard) beginDiscussion(ctx context.Context, key [32]byte) func(bool) {
	g.discussionMu.Lock()
	defer g.discussionMu.Unlock()
	t := g.turn.Load()
	if t == nil || g.revoked.Load() || t.Phase != "RunningReview" || g.pendingNote || g.notes[key] {
		return nil
	}
	if g.blocker != t && g.d.db.BeginDiscussion(ctx, *t) != nil {
		return nil
	}
	if g.notes == nil {
		g.notes = make(map[[32]byte]bool)
	}
	g.notes[key], g.pendingNote = true, true
	return func(blocking bool) {
		g.discussionMu.Lock()
		defer g.discussionMu.Unlock()
		if g.turn.Load() != t || g.revoked.Load() {
			return
		}
		if blocking {
			g.blocker = t
		}
		if g.blocker == nil && g.d.db.ConfirmOptionalDiscussion(ctx, *t) != nil {
			return
		}
		g.pendingNote = false
	}
}
