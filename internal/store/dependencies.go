package store

import (
	"context"
	"database/sql"
	"regexp"
)

// Limit stored display text to known states and bounded numeric paths.
var dependencyReason = regexp.MustCompile(`^((awaiting merge|wrong target|ambiguous changes|external dependency|evidence unavailable) #[1-9][0-9]{0,18}|cycle #[1-9][0-9]{0,18}( → #[1-9][0-9]{0,18})+)$`)

// WaitForDependency retains the pending action without creating a run.
func (s *Store) WaitForDependency(ctx context.Context, t Task, reason string) (Task, error) {
	return s.change(ctx, t, func(_ *sql.Tx, current *Task) error {
		if !current.Pending || current.Paused || current.RunID != 0 || len(reason) > 2048 || !dependencyReason.MatchString(reason) {
			return ErrStale
		}
		if current.Reason == reason {
			return errUnchanged
		}
		current.Reason = reason
		return nil
	})
}

// DisplayPhase distinguishes waiting claims without changing recovery phases.
func DisplayPhase(phase, reason string) string {
	if phase == "Pending" && len(reason) <= 2048 && dependencyReason.MatchString(reason) {
		return "Waiting"
	}
	return phase
}
