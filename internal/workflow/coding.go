// Package workflow makes task decisions from verified facts without side effects.
package workflow

// Action is the next step of one implementation task.
type Action uint8

const (
	Skip Action = iota
	Claim
	Prompt
	Block
	Review
)

// Decision pairs an action with a stable diagnostic code for blocked tasks.
type Decision struct {
	Action Action
	Reason string
}

// Pickup prevents repeated polls and control changes from starting another writer.
func Pickup(eligible, claimed, stopped bool) Decision {
	if !eligible || claimed || stopped {
		return Decision{Action: Skip}
	}
	return Decision{Action: Claim}
}

// Coding contains facts observed before the first prompt or after a turn.
// Verified requires a unique platform match against the workspace head.
// SafeToContinue means no remote effect is in doubt.
type Coding struct {
	Authorized, Stopped, Ambiguous, Verified, SafeToContinue bool
	Turns, Limit                                             int
}

// Decide gives controls and uncertain evidence precedence over continuation.
func (c Coding) Decide() Decision {
	switch {
	case c.Stopped:
		return Decision{Block, "interrupted"}
	case !c.Authorized:
		return Decision{Block, "authorization"}
	case c.Ambiguous:
		return Decision{Block, "ambiguous"}
	case c.Verified && c.Turns > 0:
		return Decision{Action: Review}
	case c.Verified || !c.SafeToContinue:
		return Decision{Block, "uncertain"}
	case c.Turns < 0 || c.Turns >= c.Limit:
		return Decision{Block, "turn_limit"}
	default:
		return Decision{Action: Prompt}
	}
}
