package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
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
		if err != nil {
			return err
		}
		return carryFetchSchedule(ctx, tx, *c)
	})
	if err == nil {
		next.RetryStep = step
	}
	return next, err
}

// Admission and a dependency wait change the control key without
// consuming a fetch attempt. Leave the original deadline in place.
func carryFetchSchedule(ctx context.Context, tx *sql.Tx, t Task) error {
	if t.Reason != StartupFetch || t.FetchDue == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE fetch_failures SET version=version+1 WHERE run_id=? AND version=?`, t.RunID, t.Version)
	return err
}

// FinishRetry retires a rejected intent or restores observation after verified
// platform reads. A reserved replacement run already consumed its own intent.
func (s *Store) FinishRetry(ctx context.Context, t Task, verified bool) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Paused || c.Phase != "Blocked" || c.RetryStep == "" || c.RetryStep != t.RetryStep {
			return ErrStale
		}
		if !verified {
			return carryFetchSchedule(ctx, tx, *c)
		}
		proof, err := readRecovery(ctx, tx, *c)
		if err != nil || !proof.Exited || !proof.Verified || !VerificationFailure(c.Reason) || c.RetryStep != "verify" || c.PullRequest <= 0 {
			return ErrStale
		}
		c.Phase, c.Reason = "Reviewing", ""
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

// Backoff belongs to one task version and revision. Attempt is the next
// read's zero-based index. Zero means there is no pending retry.
type Backoff struct {
	Attempt, MaxRetries int
	DueMillis           int64
	Advanced            bool
	PendingWorker       bool // retry the admitted worker after dependency screening
}

// SaveBackoff checkpoints a transient result before publishing the timer.
// A later failure can only increment the attempt and preserve a consumed
// advance. A new task version starts an independent budget.
func (s *Store) SaveBackoff(ctx context.Context, t Task, attempt, limit int, due time.Time, pendingWorker bool) error {
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO task_backoff(task_id,version,run_id,head,attempt,max_retries,due_ms,advanced,pending_worker)
 SELECT id,version,?,head_sha,?,?,?,0,? FROM tasks
 WHERE id=? AND version=? AND head_sha=? AND paused=0 AND cancelled=0
 AND coalesce((SELECT max(id) FROM runs WHERE task_id=tasks.id),0)=?
 ON CONFLICT(task_id) DO UPDATE SET version=excluded.version,run_id=excluded.run_id,head=excluded.head,
 attempt=excluded.attempt,max_retries=excluded.max_retries,due_ms=excluded.due_ms,pending_worker=excluded.pending_worker,
 advanced=CASE WHEN version=excluded.version THEN advanced ELSE 0 END
 WHERE version<>excluded.version OR (attempt+1=excluded.attempt AND (attempt=0 OR (excluded.max_retries<=max_retries AND pending_worker=excluded.pending_worker)))
 RETURNING task_id`, t.RunID, attempt, limit, due.UnixMilli(), pendingWorker, t.ID, t.Version, t.HeadSHA, t.RunID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrStale
	}
	return err
}

// AdvanceBackoff consumes the single early check before waking the reader.
// A crash after commit makes the same retry due immediately on restart.
func (s *Store) AdvanceBackoff(ctx context.Context, t Task) error {
	var id int64
	err := s.db.QueryRowContext(ctx, `UPDATE task_backoff SET advanced=1,due_ms=0
 WHERE task_id=? AND version=? AND run_id=? AND head=? AND attempt=? AND attempt>0 AND advanced=0
 AND EXISTS(SELECT 1 FROM tasks t JOIN enabled_projects e ON e.project_id=t.project_id
 WHERE t.id=task_backoff.task_id AND t.version=task_backoff.version AND t.head_sha=task_backoff.head
 AND t.paused=0 AND t.cancelled=0 AND coalesce((SELECT max(id) FROM runs WHERE task_id=t.id),0)=task_backoff.run_id)
 RETURNING task_id`, t.ID, t.Version, t.RunID, t.HeadSHA, t.Backoff.Attempt).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrStale
	}
	return err
}

// FinishBackoff ends a completed observation series. Mergeability may still
// be pending on the same task version, so keep the early-check receipt even
// when a later regular poll gets its own read budget.
func (s *Store) FinishBackoff(ctx context.Context, t Task) error {
	// A blocked task needs a fresh key for recovery. Retire the consumed
	// check with its version so replaying the old key cannot admit a run.
	if t.Phase == "Blocked" && t.Backoff.Advanced && t.Backoff.Attempt > 0 && t.RetryStep == "" {
		_, err := s.change(ctx, t, func(_ *sql.Tx, current *Task) error {
			if current.Backoff != t.Backoff {
				return errUnchanged
			}
			return nil
		})
		if errors.Is(err, ErrStale) {
			// The observation or a concurrent control already changed the key.
			return nil
		}
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE task_backoff SET attempt=0,max_retries=0,due_ms=0,pending_worker=0
 WHERE task_id=? AND version=? AND run_id=? AND head=? AND attempt=? AND pending_worker=?`, t.ID, t.Version, t.RunID, t.HeadSHA, t.Backoff.Attempt, t.Backoff.PendingWorker)
	return err
}
