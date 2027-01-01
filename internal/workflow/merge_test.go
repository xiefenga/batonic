package workflow

import (
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

func TestMergeReadiness(t *testing.T) {
	id := platform.MergeIdentity{Host: "github.com", Repository: "org/repo", RepositoryID: 1, OwnerID: 2, CoderID: 3, ReviewerID: 4, MergerID: 5}
	pr := platform.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: strings.Repeat("b", 40)}
	ready := MergeEvidence{Identity: id, Change: pr, AuthorID: id.CoderID, ApproverID: id.ReviewerID, ApprovedHead: pr.HeadSHA, ChecksHead: pr.HeadSHA, Authorized: true, Managed: true, OpenNonDraft: true, WriterIdle: true, RequiredChecksSatisfied: true, DiscussionsClear: true, ConflictFree: true, RequirementsVerified: true, QueuePolicyKnown: true, ConditionalDirect: true}
	if w, reason := ready.MergeReadiness(id, pr); reason != "" || w.Queue || !w.Valid() {
		t.Fatal(w, reason)
	}
	for name, mutate := range map[string]func(*MergeEvidence){
		"empty":               func(e *MergeEvidence) { *e = MergeEvidence{} },
		"retargeted":          func(e *MergeEvidence) { e.Change.Target = "release" },
		"wrong project":       func(e *MergeEvidence) { e.Identity.RepositoryID++ },
		"wrong author":        func(e *MergeEvidence) { e.AuthorID = id.OwnerID },
		"self approval":       func(e *MergeEvidence) { e.ApproverID = id.CoderID },
		"draft":               func(e *MergeEvidence) { e.OpenNonDraft = false },
		"unmanaged":           func(e *MergeEvidence) { e.Managed = false },
		"old checks":          func(e *MergeEvidence) { e.ChecksHead = strings.Repeat("c", 40) },
		"blocking discussion": func(e *MergeEvidence) { e.DiscussionsClear = false },
		"conflict":            func(e *MergeEvidence) { e.ConflictFree = false },
		"unverified rules":    func(e *MergeEvidence) { e.RequirementsVerified = false },
		"unknown queue":       func(e *MergeEvidence) { e.QueuePolicyKnown = false },
		"required queue":      func(e *MergeEvidence) { e.QueueRequired = true },
		"no SHA condition":    func(e *MergeEvidence) { e.ConditionalDirect = false },
	} {
		t.Run(name, func(t *testing.T) {
			e := ready
			mutate(&e)
			if w, reason := e.MergeReadiness(id, pr); reason == "" || w.Valid() {
				t.Fatal("accepted incomplete evidence")
			}
		})
	}
}
