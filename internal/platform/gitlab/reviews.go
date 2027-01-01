// Package gitlab maps GitLab merge request evidence to workflow facts.
package gitlab

import "github.com/xiefenga/batonic/internal/platform"

// ReviewRound identifies a review attempt within one MR. Number starts at
// one and changes even when a new review targets the same commit.
type ReviewRound struct {
	HeadSHA string
	Number  int
}

// ApprovalProof attributes the still-active approval to a SHA-checked action.
// The collector must establish this independently of approved_by, for example
// by verifying absence (after withdrawal if needed) before the round and a
// fresh approval for this SHA during it. Leave zero if attribution is unknown.
type ApprovalProof struct {
	ActorID int64
	Round   ReviewRound
}

// Note describes a discussion note. Finding marks a required fix, excluding
// suggestions alone, ordinary comments and replies.
type Note struct {
	Evidence                      string
	AuthorID                      int64
	Resolvable, Resolved, Finding bool
}

// ReviewEvidence is a complete snapshot for one verified host and MR.
// Observed identifies the round and head checked across collection. Include
// only findings and requests applicable to that round, never historical events.
// ApprovedBy contains numeric user IDs only. Aggregate approved is ignored.
// ActiveChangeRequests contains numeric actors with active requested_changes
// and is meaningful only on deployments supporting that signal.
type ReviewEvidence struct {
	OwnerInputs            platform.ReviewInputs
	Observed               ReviewRound
	ApprovedBy             []int64
	Approval               ApprovalProof
	Notes                  []Note
	SupportsChangeRequests bool
	ActiveChangeRequests   []int64
}

// Verdict maps evidence for the registered Reviewer to workflow.Evaluation.Verdict.
// An empty verdict means no current signal. CONFLICT blocks the workflow when
// evidence is contradictory or unsafe to attribute.
func (e ReviewEvidence) Verdict(current ReviewRound, reviewerID int64) string {
	if reviewerID <= 0 || current.HeadSHA == "" || current.Number <= 0 {
		return "CONFLICT"
	}
	if e.Observed != current {
		return ""
	}

	var approved, changes bool
	for _, id := range e.ApprovedBy {
		if id <= 0 {
			return "CONFLICT"
		}
		if id == reviewerID {
			if e.Approval.ActorID != reviewerID || e.Approval.Round != current {
				return "CONFLICT"
			}
			approved = true
		}
	}
	for _, note := range e.Notes {
		if !note.Finding || !note.Resolvable || note.Resolved {
			continue
		}
		if note.AuthorID <= 0 {
			return "CONFLICT"
		}
		if note.AuthorID == reviewerID {
			changes = true
		}
	}
	if e.SupportsChangeRequests {
		for _, id := range e.ActiveChangeRequests {
			if id <= 0 {
				return "CONFLICT"
			}
			if id == reviewerID {
				changes = true
			}
		}
	}
	switch {
	case approved && changes:
		return "CONFLICT"
	case approved:
		return "APPROVED"
	case changes:
		return "CHANGES_REQUESTED"
	default:
		return ""
	}
}
