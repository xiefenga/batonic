package workflow

const (
	// Wait releases the agent slot until the next platform observation.
	Wait Action = iota + Review + 1
	// Repair resumes the original Coder on the existing branch.
	Repair
	// AwaitMerge means the current revision passed both applicable gates.
	AwaitMerge
	// Complete records a confirmed remote merge.
	Complete
)

// Evaluation contains a single revision's review and CI observations. The
// dispatcher validates repository and actor identities before constructing it.
// Open thread counts are display metadata, never a verdict.
type Evaluation struct {
	Head, ObservedHead, Base, ObservedBase string
	Merged, Closed, Stopped, Authorized    bool
	Verdict                                string
	Reviewed, Conflict                     bool
	Mode, CIHead, CI                       string
	AbsenceConfirmed, TimedOut             bool
	Rounds, MaxRounds                      int
}

// Decide evaluates both gates without starting another run for a duplicate
// event. The store arbitrates concurrent decisions against the same version.
func (e Evaluation) Decide() Decision {
	switch {
	case e.Stopped:
		return Decision{Action: Skip}
	case e.Head == "" || e.Head != e.ObservedHead:
		return Decision{Block, "head_changed"}
	case e.Merged:
		return Decision{Action: Complete}
	case e.Closed:
		return Decision{Block, "closed_unmerged"}
	case e.Conflict:
		return Decision{Block, "merge_conflict"}
	case e.Base == "" || e.Base != e.ObservedBase:
		return Decision{Block, "base_changed"}
	case !e.Authorized:
		return Decision{Block, "authorization"}
	}
	switch e.Verdict {
	case "":
		if e.Reviewed {
			return Decision{Block, "review_missing"}
		}
		return Decision{Action: Review}
	case "DISMISSED":
		return Decision{Block, "review_dismissed"}
	case "APPROVED", "CHANGES_REQUESTED", "LOCAL_PASS", "LOCAL_CHANGES":
	default:
		return Decision{Block, "review_conflict"}
	}
	failed := false
	switch e.Mode {
	case "disabled":
	case "auto", "required":
		if e.CIHead != e.Head {
			return Decision{Block, "head_changed"}
		}
		switch e.CI {
		case "passed":
		case "failed":
			failed = true
		case "pending", "empty", "absent":
			if e.Mode != "auto" || e.CI != "absent" || !e.AbsenceConfirmed {
				if e.TimedOut {
					return Decision{Block, "ci_timeout"}
				}
				return Decision{Action: Wait}
			}
		default:
			return Decision{Block, "ci_infrastructure"}
		}
	default:
		return Decision{Block, "configuration"}
	}
	if failed || e.Verdict == "CHANGES_REQUESTED" || e.Verdict == "LOCAL_CHANGES" {
		if e.Rounds >= e.MaxRounds {
			return Decision{Block, "repair_limit"}
		}
		return Decision{Action: Repair}
	}
	return Decision{Action: AwaitMerge}
}

// WriteStopped identifies safety blocks a restored trigger cannot clear.
func WriteStopped(reason string) bool {
	switch reason {
	case "permission", "authentication", "authorization", "merge_conflict", "base_changed", "head_changed", "closed_unmerged":
		return true
	}
	return false
}

// RepairContext groups findings for one revision. Only Decide can authorize
// a repair. A conflict requires separate sync admission. Infrastructure failures are never work
// to dispatch to a Coder.
type RepairContext struct {
	Conflict, ChangesRequested, Failed, Infrastructure bool
}

// Actions returns the independent findings in stable display order.
func (r RepairContext) Actions() []string {
	var actions []string
	if r.Conflict {
		actions = append(actions, "Merge conflict - inspect target")
	}
	if r.ChangesRequested {
		actions = append(actions, "Changes requested - address review")
	}
	if r.Infrastructure {
		actions = append(actions, "CI infrastructure - check service")
	}
	if r.Failed {
		actions = append(actions, "CI failed - inspect failed checks")
	}
	return actions
}
