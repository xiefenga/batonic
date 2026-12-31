package daemon

import (
	"context"
	"strings"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

// Reauthorization is read-only on the provider and cannot reserve a writer.
// Old content hashes cannot establish identity after an edit. Require the
// operator's exact run, version and revision plus two consistent observations.
func (d dispatcher) reauthorizeChange(ctx context.Context, t store.Task, r Resume) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	if t.Phase != "Blocked" || t.Reason != "authorization" || strings.HasPrefix(t.IssueDigest, "id:") || t.PullRequest != 0 || t.Paused || t.Cancelled || t.CoderID != d.p.CoderID || t.RunID != r.Run || t.Version != r.Version || r.Branch == "" || r.SHA == "" {
		return Result{}, store.ErrStale
	}
	run, err := d.db.Recovery(ctx, t)
	if err != nil || !run.Exited || !d.exactRun(ctx, t, run) {
		return Result{}, store.ErrStale
	}
	previous, err := d.db.GitHubTarget(ctx, t)
	if err != nil {
		return Result{}, err
	}
	var first changeProof
	for pass := range 2 {
		local, ok := d.inspectRun(ctx, t, run)
		if !ok || local.Branch != r.Branch || local.SHA != r.SHA {
			return Result{}, store.ErrStale
		}
		proof, err := d.openChange(ctx, t, r, previous)
		if err != nil || pass > 0 && proof != first {
			return Result{}, store.ErrStale
		}
		first = proof
	}
	after, ok := d.inspectRun(ctx, t, run)
	if !ok || after.Branch != r.Branch || after.SHA != r.SHA || !d.compatible(ctx, t) || !d.exactRun(ctx, t, run) {
		return Result{}, store.ErrStale
	}
	next, err := d.db.ReauthorizeChange(ctx, t, first.pull, previous, first.tip, first.identity)
	return result(next), err
}

type changeProof struct {
	pull                platform.PullRequest
	identity, tip, base string
	mr                  int64
}

func (d dispatcher) openChange(ctx context.Context, t store.Task, r Resume, previous string) (changeProof, error) {
	var proof changeProof
	verifier, ok := d.source.(interface{ VerifyCoder(context.Context) error })
	if !ok || verifier.VerifyCoder(ctx) != nil {
		return proof, store.ErrStale
	}
	repo := d.p.Repository
	pr, err := d.source.DiscoverPullRequest(ctx, repo, t.Issue, t.Target, r.Branch, r.SHA)
	if err != nil || pr == nil || pr.Number <= 0 || pr.Branch != r.Branch || pr.HeadSHA != r.SHA || pr.Target != t.Target {
		return proof, store.ErrStale
	}
	proof.pull = *pr
	var v platform.Revision
	if d.lab != nil {
		v, proof.mr, err = d.lab.Revision(ctx, *pr, t.Issue, d.p.ReviewerID)
		proof.tip = v.BaseSHA
		if err == nil && previous != proof.tip {
			err = d.lab.VerifyAdvance(ctx, previous, proof.tip)
		}
	} else {
		v, err = d.remote.ObservePullRequest(ctx, repo, t.Issue, pr.Number, d.p.ReviewerID, t.Target, r.Branch)
		proof.tip = v.TargetSHA
		if err == nil {
			err = d.remote.VerifyTarget(ctx, repo, t.BaselineSHA, previous, v.BaseSHA, proof.tip)
		}
	}
	if err != nil || v.Closed || v.Merged || v.Conflict || !strings.EqualFold(v.IssueState, "open") || v.HeadSHA != r.SHA || v.BaseSHA == "" {
		return proof, store.ErrStale
	}
	proof.base = v.BaseSHA
	if head, err := d.source.BranchSHA(ctx, repo, r.Branch); err != nil || head != r.SHA {
		return proof, store.ErrStale
	}
	i, err := d.source.RecheckIssue(ctx, repo, t.Issue, d.labels())
	if err != nil || !i.Eligible || i.Incomplete || i.Number != t.Issue || i.ID <= 0 {
		return proof, store.ErrStale
	}
	target, err := d.codingTarget(ctx, i)
	if err != nil || target != t.Target {
		return proof, store.ErrStale
	}
	proof.identity = issueDigest(i)
	return proof, nil
}
