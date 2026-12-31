package store

import (
	"context"
	"database/sql"
)

const grantSchema = `CREATE TABLE IF NOT EXISTS repair_grants (
 task_id INTEGER NOT NULL REFERENCES tasks(id),
 version INTEGER NOT NULL,
 head TEXT NOT NULL,
 round INTEGER NOT NULL,
 evidence TEXT NOT NULL CHECK(length(evidence)=64),
 state TEXT NOT NULL CHECK(state IN ('pending','used','invalidated')),
 used_run INTEGER UNIQUE REFERENCES runs(id),
 PRIMARY KEY(task_id,version)
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS pending_grant ON repair_grants(task_id) WHERE state='pending';
PRAGMA user_version=16;`

// GrantRepair returns one exhausted task to normal observation. The snapshot
// version and the exit certificate are checked inside the write transaction.
func (s *Store) GrantRepair(ctx context.Context, t Task, limit int, evidence string) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Phase != "Blocked" || c.Reason != "repair_limit" || c.Paused || c.PullRequest <= 0 || c.Grant != "" || c.RepairRounds < limit || limit < 0 || len(evidence) != 64 || !fullSHA(evidence) {
			return ErrStale
		}
		var ok bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs r JOIN run_recovery x ON x.run_id=r.id AND x.writer=r.writer
 JOIN enabled_projects p ON p.project_id=? WHERE r.id=? AND r.task_id=? AND r.ended_at IS NOT NULL AND x.exited=1)`, c.ProjectID, c.RunID, c.ID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrStale
		}
		c.Phase, c.Reason, c.Grant = "Reviewing", "", evidence
		_, err := tx.ExecContext(ctx, `INSERT INTO repair_grants(task_id,version,head,round,evidence,state) VALUES(?,?,?,?,?,'pending')`, c.ID, c.Version, c.HeadSHA, c.RepairRounds+1, evidence)
		return err
	})
}

// Preserve an unused grant across session setup and explicitly retryable
// startup failures. Controls and incompatible observations retire it.
func settleGrant(ctx context.Context, tx *sql.Tx, t *Task) error {
	if t.Grant == "" {
		return nil
	}
	if !t.Paused && !t.Cancelled && (t.Phase == "Reviewing" || t.Phase == "Repairing" || t.Phase == "Blocked" && t.Turns == 0 && (StartupFailure(t.Reason) || t.Reason == "interrupted")) {
		return nil
	}
	t.Grant = ""
	_, err := tx.ExecContext(ctx, `UPDATE repair_grants SET state='invalidated' WHERE task_id=? AND state='pending'`, t.ID)
	return err
}

func consumeGrant(ctx context.Context, tx *sql.Tx, t *Task) error {
	if t.Grant == "" {
		return nil
	}
	var id int64
	err := tx.QueryRowContext(ctx, `UPDATE repair_grants SET state='used',used_run=? WHERE task_id=? AND state='pending'
 AND head=? AND round=? AND evidence=? RETURNING task_id`, t.RunID, t.ID, t.HeadSHA, t.RepairRounds+1, t.Grant).Scan(&id)
	t.Grant = ""
	if err == sql.ErrNoRows {
		return ErrStale
	}
	return err
}

func grantFields(version int) string {
	if version < 16 {
		return "'',0"
	}
	return `coalesce((SELECT state FROM repair_grants WHERE task_id=t.id ORDER BY version DESC LIMIT 1),''),
 (SELECT count(*) FROM repair_grants WHERE task_id=t.id AND state='used')`
}
