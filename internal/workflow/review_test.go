package workflow

import "testing"

func TestEvaluation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Evaluation)
		action Action
		reason string
	}{
		{"conflict despite optional cancellation", func(e *Evaluation) { e.Conflict = true; e.Verdict = "CHANGES_REQUESTED" }, Block, "merge_conflict"},
		{"required tests failed after approval", func(e *Evaluation) { e.Mode = "required"; e.CI = "failed" }, Repair, ""},
		{"unknown requirements after approval", func(e *Evaluation) { e.CI = "infrastructure" }, Block, "ci_infrastructure"},
		{"green", func(*Evaluation) {}, AwaitMerge, ""},
		{"no verdict", func(e *Evaluation) { e.Verdict = ""; e.CI = "pending" }, Review, ""},
		{"missing after execution", func(e *Evaluation) { e.Verdict = ""; e.Reviewed = true }, Block, "review_missing"},
		{"withdrawn", func(e *Evaluation) { e.Verdict = "DISMISSED" }, Block, "review_dismissed"},
		{"conflict", func(e *Evaluation) { e.Verdict = "unknown" }, Block, "review_conflict"},
		{"old approval", func(e *Evaluation) { e.ObservedHead = "old" }, Block, "head_changed"},
		{"old checks", func(e *Evaluation) { e.CIHead = "old"; e.CI = "failed" }, Block, "head_changed"},
		{"target changed", func(e *Evaluation) { e.ObservedBase = "new" }, Block, "base_changed"},
		{"simultaneous", func(e *Evaluation) { e.Verdict = "CHANGES_REQUESTED"; e.CI = "failed" }, Repair, ""},
		{"review only", func(e *Evaluation) { e.Verdict = "CHANGES_REQUESTED" }, Repair, ""},
		{"tests only", func(e *Evaluation) { e.CI = "failed" }, Repair, ""},
		{"pending checks", func(e *Evaluation) { e.Verdict = "CHANGES_REQUESTED"; e.CI = "pending" }, Wait, ""},
		{"first empty", func(e *Evaluation) { e.CI = "absent" }, Wait, ""},
		{"configured", func(e *Evaluation) { e.CI = "empty"; e.AbsenceConfirmed = true }, Wait, ""},
		{"no CI", func(e *Evaluation) { e.CI = "absent"; e.AbsenceConfirmed = true }, AwaitMerge, ""},
		{"required", func(e *Evaluation) {
			e.Mode = "required"
			e.CI = "absent"
			e.AbsenceConfirmed = true
			e.TimedOut = true
		}, Block, "ci_timeout"},
		{"disabled", func(e *Evaluation) { e.Mode = "disabled"; e.CIHead = ""; e.CI = "failed" }, AwaitMerge, ""},
		{"infrastructure", func(e *Evaluation) { e.CI = "infrastructure"; e.Verdict = "CHANGES_REQUESTED" }, Block, "ci_infrastructure"},
		{"fourth repair", func(e *Evaluation) { e.Rounds = 3; e.CI = "failed" }, Block, "repair_limit"},
		{"conflicting", func(e *Evaluation) { e.Conflict = true }, Block, "merge_conflict"},
		{"merged stale", func(e *Evaluation) { e.Merged = true; e.ObservedHead = "old"; e.Authorized = false }, Block, "head_changed"},
		{"unmerged", func(e *Evaluation) { e.Closed = true }, Block, "closed_unmerged"},
		{"paused", func(e *Evaluation) { e.Stopped = true }, Skip, ""},
		{"revoked", func(e *Evaluation) { e.Authorized = false }, Block, "authorization"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := Evaluation{Head: "a", ObservedHead: "a", Base: "b", ObservedBase: "b", Authorized: true, Verdict: "APPROVED", Mode: "auto", CIHead: "a", CI: "passed", MaxRounds: 3}
			tc.change(&e)
			want := Decision{tc.action, tc.reason}
			for range 2 {
				if got := e.Decide(); got != want {
					t.Fatal(got, want)
				}
			}
		})
	}
}
