package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
)

// Limit stored display text to known states and bounded numeric paths.
var dependencyReason = regexp.MustCompile(`^((awaiting merge|wrong target|ambiguous changes|external dependency|evidence unavailable) #[1-9][0-9]{0,18}|cycle #[1-9][0-9]{0,18}( → #[1-9][0-9]{0,18})+)$`)

// WaitForDependency retains the pending action without creating a run.
func (s *Store) WaitForDependency(ctx context.Context, t Task, reason string) (Task, error) {
	return s.change(ctx, t, func(_ *sql.Tx, current *Task) error {
		if !current.Pending || current.Paused || current.Phase != "Pending" || len(reason) > 2048 || !dependencyReason.MatchString(reason) {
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

// Retire only the initial, unused reservation. No process, prompt or remote
// effect may precede the owner's BeforeLaunch attestation. Keep the target
// and issue binding, but select a fresh baseline after the dependency clears.
func (s *Store) deferImplementation(ctx context.Context, t Task, reason string) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if len(reason) > 2048 || !s.owns(c) || c.Phase != "Coding" || c.Revoked || c.SessionID != "" || c.Turns != 0 || c.PullRequest != 0 || c.HeadSHA != "" || c.Pending {
			return ErrStale
		}
		var id int64
		err := tx.QueryRowContext(ctx, `UPDATE runs SET purpose='unstarted_implementation',status='blocked',reason='not_launched',ended_at=unixepoch()
 WHERE id=? AND task_id=? AND purpose='implementation' AND role='Coder' AND status='running' AND ended_at IS NULL
 AND NOT EXISTS(SELECT 1 FROM run_recovery WHERE run_id=runs.id)
 AND NOT EXISTS(SELECT 1 FROM publication_effects WHERE run_id=runs.id)
 RETURNING id`, c.RunID, c.ID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO pending_actions(task_id,kind) VALUES(?,'implement')`, c.ID); err != nil {
			return err
		}
		c.Pending, c.Phase, c.Reason = true, "Pending", reason
		c.Workspace, c.BaselineSHA, c.InitialSHA = "", "", ""
		return nil
	})
}
