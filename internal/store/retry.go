package store

import (
	"context"
	"database/sql"
	"errors"
)

// QueueRetry advances the control key and records one intent in the same
// transaction. Any later version change (including a run reservation or
// control) invalidates it. Keep at most one record per task.
func (s *Store) QueueRetry(ctx context.Context, t Task, step string) (Task, error) {
	next, err := s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Paused || c.Pending || c.Phase != "Blocked" || c.RetryStep != "" || step == "" || c.Reason != t.Reason {
			return ErrStale
		}
		var id int64
		err := tx.QueryRowContext(ctx, `INSERT INTO task_retries(task_id,version,run_id,head,step)
 SELECT task_id,?,id,?,? FROM runs WHERE id=? AND task_id=? AND ended_at IS NOT NULL
 AND EXISTS(SELECT 1 FROM enabled_projects WHERE project_id=?)
 ON CONFLICT(task_id) DO UPDATE SET version=excluded.version,run_id=excluded.run_id,head=excluded.head,step=excluded.step
 RETURNING task_id`, c.Version+1, c.HeadSHA, step, c.RunID, c.ID, c.ProjectID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		return err
	})
	if err == nil {
		next.RetryStep = step
	}
	return next, err
}

// FinishRetry retires a rejected intent or restores observation after verified
// platform reads. A reserved replacement run already consumed its own intent.
func (s *Store) FinishRetry(ctx context.Context, t Task, verified bool) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Paused || c.Phase != "Blocked" || c.RetryStep == "" || c.RetryStep != t.RetryStep {
			return ErrStale
		}
		if verified {
			proof, err := readRecovery(ctx, tx, *c)
			if err != nil || !proof.Exited || !proof.Verified || !VerificationFailure(c.Reason) || c.RetryStep != "verify" || c.PullRequest <= 0 {
				return ErrStale
			}
			c.Phase, c.Reason = "Reviewing", ""
		}
		return nil
	})
}

// VerificationFailure identifies read and CI blocks eligible for a new
// observation when the current revision has a verified, exited run.
func VerificationFailure(reason string) bool {
	switch reason {
	case "retry_exhausted", "rate_limit", "ci_timeout", "ci_infrastructure":
		return true
	}
	return false
}
