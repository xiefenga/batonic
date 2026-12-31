package platform

import (
	"encoding/hex"
	"strings"
)

// MergeIdentity pins a daemon-only registration to one repository and actor.
type MergeIdentity struct {
	Host, Repository                                     string
	RepositoryID, OwnerID, CoderID, ReviewerID, MergerID int64
}

// Valid requires independent numeric identities on the registered host.
func (m MergeIdentity) Valid() bool {
	ids := []int64{m.OwnerID, m.CoderID, m.ReviewerID, m.MergerID}
	for i, id := range ids {
		if id <= 0 {
			return false
		}
		for _, other := range ids[:i] {
			if id == other {
				return false
			}
		}
	}
	return m.Host != "" && m.Repository != "" && m.RepositoryID > 0
}

// MergeWrite is a single conditional operation. Queue never allows direct fallback.
type MergeWrite struct {
	Method      string
	Identity    MergeIdentity
	PullRequest PullRequest
	Queue       bool
}

// Valid rejects missing revision preconditions before any write.
func (w MergeWrite) Valid() bool {
	p := w.PullRequest
	_, err := hex.DecodeString(p.HeadSHA)
	return (w.Method == "squash" || w.Method == "merge" || w.Method == "rebase") && w.Identity.Valid() && p.Number > 0 && p.Target != "" && p.Branch != "" && p.Target != p.Branch && len(p.HeadSHA) == 40 && err == nil && p.HeadSHA != strings.Repeat("0", 40)
}

// MergeReceipt identifies a native operation. The zero value is inconclusive.
// Even successful admission does not prove a merge.
type MergeReceipt struct {
	ID               string
	Queued, Rejected bool
}

// MergePolicy is returned only for a verified open, non-draft change with
// satisfied platform requirements. An unavailable policy must return an error.
type MergePolicy struct {
	Queue           bool
	RequirePipeline bool
}
