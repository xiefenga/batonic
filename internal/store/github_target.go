package store

import (
	"context"
	"database/sql"
)

// GitHubTarget returns the last verified tip, starting at the coding baseline.
func (s *Store) GitHubTarget(ctx context.Context, t Task) (string, error) {
	var tip string
	err := s.db.QueryRowContext(ctx, `SELECT coalesce((SELECT tip FROM github_targets WHERE task_id=?),?)`, t.ID, t.BaselineSHA).Scan(&tip)
	return tip, err
}

// AdvanceGitHubTarget checkpoints read evidence without changing the active
// run's reservation or the original workspace baseline.
func (s *Store) AdvanceGitHubTarget(ctx context.Context, t Task, previous, tip string) error {
	if !fullSHA(tip) || !fullSHA(previous) {
		return ErrStale
	}
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO github_targets(task_id,tip)
 SELECT id,? FROM tasks WHERE id=? AND version=? AND paused=? AND cancelled=0
 AND coalesce((SELECT tip FROM github_targets WHERE task_id=tasks.id),?)=?
 ON CONFLICT(task_id) DO UPDATE SET tip=excluded.tip RETURNING task_id`, tip, t.ID, t.Version, t.Paused, t.BaselineSHA, previous).Scan(&id)
	if err == sql.ErrNoRows {
		return ErrStale
	}
	return err
}

// RecoverGitHubReview requeues observation only for a completed, verified
// implementation with exit proof and no prior review or pending writer.
func (s *Store) RecoverGitHubReview(ctx context.Context, t Task, tip string) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Phase != "Blocked" || c.Reason != "uncertain" || c.Paused || c.Pending || c.PullRequest <= 0 || c.ReviewSHA != "" || c.RepairRounds != 0 || tip == c.BaselineSHA {
			return ErrStale
		}
		var ok bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs r
 JOIN run_recovery x ON x.run_id=r.id AND x.writer=r.writer
 JOIN github_targets g ON g.task_id=r.task_id
 WHERE r.id=? AND r.task_id=? AND r.role='Coder' AND r.purpose IN ('implementation','retry_coding')
 AND r.status='verified' AND r.reason='' AND r.ended_at IS NOT NULL AND r.turns>0
 AND r.head_sha=? AND r.pull_request=? AND r.baseline_sha=? AND x.exited AND g.tip=?
 AND NOT EXISTS(SELECT 1 FROM runs WHERE task_id=r.task_id AND (role='Reviewer' OR ended_at IS NULL))
 AND NOT EXISTS(SELECT 1 FROM gitlab_bots WHERE project_id=?))`, c.RunID, c.ID, c.HeadSHA, c.PullRequest, c.BaselineSHA, tip, c.ProjectID).Scan(&ok)
		if err != nil {
			return err
		}
		if !ok {
			return ErrStale
		}
		c.Phase, c.Reason = "Reviewing", ""
		return nil
	})
}
