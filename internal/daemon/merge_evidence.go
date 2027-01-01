package daemon

import (
	"context"
	"strings"

	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

// mergeEvidence adds strict provider observations to the independently
// verified Merger policy. Never use retained dashboard findings as proof.
func (d dispatcher) mergeEvidence(ctx context.Context, t store.Task, e workflow.MergeEvidence) (workflow.MergeEvidence, error) {
	var none workflow.MergeEvidence
	id := e.Identity
	if !id.Valid() || d.p.ID != t.ProjectID || id.Host != d.p.Host || id.Repository != d.p.Repository || id.RepositoryID != d.p.RepositoryID || id.CoderID != d.p.CoderID || id.ReviewerID != d.p.ReviewerID {
		return none, store.ErrStale
	}
	pr, err := d.source.DiscoverPullRequest(ctx, d.p.Repository, t.Issue, t.Target, t.Branch, t.HeadSHA)
	if err != nil {
		return none, err
	}
	if pr == nil || *pr != e.Change || pr.Number != t.PullRequest || pr.HeadSHA != t.HeadSHA || pr.Target != t.Target || pr.Branch != t.Branch {
		return none, store.ErrStale
	}
	// Always check platform requirements, even when workflow CI is disabled.
	ci, err := d.ci(ctx, t)
	if err != nil {
		return none, err
	}
	r, err := d.readRevision(ctx, t)
	if err != nil {
		return none, err
	}
	if r.Merged || r.Closed || r.HeadSHA != t.HeadSHA || r.BaseSHA != t.BaselineSHA || r.TargetSHA == "" || !strings.EqualFold(r.IssueState, "open") {
		return none, store.ErrStale
	}
	authorized, err := d.authority(ctx, t)
	if err != nil {
		return none, err
	}
	e.Authorized = e.Authorized && authorized
	e.Managed = true
	e.TargetSHA = r.TargetSHA
	e.AuthorID = id.CoderID
	e.ApproverID, e.ApprovedHead = 0, ""
	if r.ReviewObserved && r.Verdict == "APPROVED" {
		e.ApproverID, e.ApprovedHead = id.ReviewerID, r.HeadSHA
	}
	e.DiscussionsClear = r.OpenThreads == 0
	e.PipelinePassed = ci.State == "passed"
	e.ConflictFree = !r.MergeUnknown && !r.Conflict
	e.ChecksHead = ci.HeadSHA
	// Absence is conclusive only after the normal discovery window and a
	// second live read. Disabled workflow CI cannot waive a platform check.
	absent := ci.State == "absent" && t.CIState == "absent" && d.cfg.CI.Mode == "auto" && t.CIStarted > 0 &&
		d.evaluate(t, r, ci.HeadSHA, false, authorized).Action == workflow.AwaitMerge
	e.RequiredChecksSatisfied = !ci.HasFailure && (ci.State == "passed" || absent)
	return e, nil
}
