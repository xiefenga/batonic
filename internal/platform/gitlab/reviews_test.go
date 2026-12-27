package gitlab

import (
	"testing"

	"github.com/xiefenga/batonic/internal/workflow"
)

func TestVerdict(t *testing.T) {
	const reviewer = 42
	current := ReviewRound{"head-b", 2}
	oldHead := ReviewRound{"head-a", 2}
	oldRound := ReviewRound{"head-b", 1}
	finding := Note{AuthorID: reviewer, Resolvable: true, Finding: true}
	proof := ApprovalProof{reviewer, current}
	approved := ReviewEvidence{Observed: current, ApprovedBy: []int64{reviewer}, Approval: proof}

	for _, tt := range []struct {
		name string
		edit func(*ReviewEvidence)
		want string
	}{
		{"current approval", nil, "APPROVED"},
		{"duplicate approvals", func(e *ReviewEvidence) {
			e.ApprovedBy = []int64{reviewer, 7, reviewer}
		}, "APPROVED"},
		{"aggregate alone has no approvers", func(e *ReviewEvidence) {
			*e = ReviewEvidence{Observed: current}
		}, ""},
		{"withdrawn approval", func(e *ReviewEvidence) { e.ApprovedBy = nil }, ""},
		{"other approver", func(e *ReviewEvidence) { e.ApprovedBy = []int64{7} }, ""},
		{"missing approver ID", func(e *ReviewEvidence) { e.ApprovedBy = []int64{reviewer, 0} }, "CONFLICT"},
		{"retained without proof", func(e *ReviewEvidence) { e.Approval = ApprovalProof{} }, "CONFLICT"},
		{"other actor proof", func(e *ReviewEvidence) { e.Approval.ActorID = 7 }, "CONFLICT"},
		{"old head proof", func(e *ReviewEvidence) { e.Approval.Round = oldHead }, "CONFLICT"},
		{"old round proof", func(e *ReviewEvidence) { e.Approval.Round = oldRound }, "CONFLICT"},
		{"late approval snapshot", func(e *ReviewEvidence) { e.Observed = oldHead }, ""},
		{"late finding snapshot", func(e *ReviewEvidence) {
			*e = ReviewEvidence{Observed: oldRound, Notes: []Note{finding}}
		}, ""},
		{"nonblocking notes and unrelated actors", func(e *ReviewEvidence) {
			e.Notes = []Note{
				{AuthorID: reviewer, Resolvable: true, Resolved: true, Finding: true},
				{AuthorID: reviewer, Finding: true},
				{AuthorID: reviewer, Resolvable: true},
				{AuthorID: 7, Resolvable: true, Finding: true},
			}
			e.SupportsChangeRequests = true
			e.ActiveChangeRequests = []int64{7}
		}, "APPROVED"},
		{"duplicate findings", func(e *ReviewEvidence) {
			*e = ReviewEvidence{Observed: current, Notes: []Note{finding, finding}}
		}, "CHANGES_REQUESTED"},
		{"unknown finding author", func(e *ReviewEvidence) {
			e.Notes = []Note{{Resolvable: true, Finding: true}}
		}, "CONFLICT"},
		{"approval and finding", func(e *ReviewEvidence) { e.Notes = []Note{finding} }, "CONFLICT"},
		{"unsupported request", func(e *ReviewEvidence) { e.ActiveChangeRequests = []int64{reviewer} }, "APPROVED"},
		{"duplicate active requests", func(e *ReviewEvidence) {
			*e = ReviewEvidence{Observed: current, SupportsChangeRequests: true, ActiveChangeRequests: []int64{reviewer, reviewer}}
		}, "CHANGES_REQUESTED"},
		{"missing requester ID", func(e *ReviewEvidence) {
			e.SupportsChangeRequests = true
			e.ActiveChangeRequests = []int64{0}
		}, "CONFLICT"},
		{"approval and request", func(e *ReviewEvidence) {
			e.SupportsChangeRequests = true
			e.ActiveChangeRequests = []int64{reviewer}
		}, "CONFLICT"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := approved
			if tt.edit != nil {
				tt.edit(&e)
			}
			got := e.Verdict(current, reviewer)
			if got != tt.want {
				t.Fatalf("Verdict = %q, want %q", got, tt.want)
			}
			eval := workflow.Evaluation{
				Head: current.HeadSHA, ObservedHead: current.HeadSHA, Base: "main", ObservedBase: "main",
				Authorized: true, Verdict: got, Mode: "disabled", MaxRounds: 1,
			}
			want := map[string]workflow.Action{
				"": workflow.Review, "APPROVED": workflow.AwaitMerge,
				"CHANGES_REQUESTED": workflow.Repair, "CONFLICT": workflow.Block,
			}
			if d := eval.Decide(); d.Action != want[tt.want] {
				t.Errorf("unexpected workflow decision %+v", d)
			}
		})
	}
}

func TestInvalidReviewTarget(t *testing.T) {
	for _, tt := range []struct {
		current ReviewRound
		id      int64
	}{
		{ReviewRound{"head", 1}, 0},
		{ReviewRound{"", 1}, 42},
		{ReviewRound{"head", 0}, 42},
	} {
		e := ReviewEvidence{Observed: tt.current}
		if got := e.Verdict(tt.current, tt.id); got != "CONFLICT" {
			t.Errorf("Verdict(%+v, %d) = %q, want CONFLICT", tt.current, tt.id, got)
		}
	}
}
