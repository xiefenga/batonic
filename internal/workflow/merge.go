package workflow

import "github.com/xiefenga/batonic/internal/platform"

// MergeEvidence contains positive proofs for a single live revision. A
// provider must establish approval using its own native revision semantics.
type MergeEvidence struct {
	PipelinePassed                                                                bool
	Method                                                                        string
	Identity                                                                      platform.MergeIdentity
	Change                                                                        platform.PullRequest
	AuthorID, ApproverID                                                          int64
	ApprovedHead, ChecksHead, TargetSHA                                           string
	Authorized, Managed, OpenNonDraft, WriterIdle                                 bool
	RequiredChecksSatisfied, DiscussionsClear, ConflictFree, RequirementsVerified bool
	QueuePolicyKnown, QueueRequired, ConditionalQueue, ConditionalDirect          bool
}

// MergeReadiness returns the preferred conditional operation or the reason
// status and execution must withhold it. An empty observation cannot pass.
func (e MergeEvidence) MergeReadiness(id platform.MergeIdentity, expected platform.PullRequest) (platform.MergeWrite, string) {
	method := e.Method
	if method == "" {
		method = "squash"
	}
	w := platform.MergeWrite{Method: method, Identity: id, PullRequest: expected, Queue: e.ConditionalQueue}
	var none platform.MergeWrite
	switch {
	case method != "merge" && method != "squash" && method != "rebase":
		return none, "choose a supported merge method"
	case !w.Valid() || e.Identity != id || e.Change != expected:
		return none, "verify the repository, branches and confirmed head"
	case !e.Authorized || !e.WriterIdle:
		return none, "verify authorization and wait for active work to finish"
	case !e.Managed || !e.OpenNonDraft || e.AuthorID != id.CoderID:
		return none, "verify an open, non-draft change by the registered Coder"
	case e.ApproverID != id.ReviewerID || e.ApprovedHead != expected.HeadSHA:
		return none, "obtain independent Reviewer approval for this head"
	case !e.RequiredChecksSatisfied || e.ChecksHead != expected.HeadSHA:
		return none, "verify all required checks on this head"
	case !e.DiscussionsClear || !e.ConflictFree || !e.RequirementsVerified:
		return none, "verify discussions, conflicts and target merge requirements"
	case !e.QueuePolicyKnown || e.QueueRequired && !e.ConditionalQueue:
		return none, "verify queue rules and support for enqueueing this exact head"
	case !e.ConditionalQueue && !e.ConditionalDirect:
		return none, "the platform cannot guarantee this head, merge manually"
	}
	return w, ""
}
