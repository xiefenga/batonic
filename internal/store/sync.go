package store

import (
	"context"
	"database/sql"
	"errors"
)

const syncSchema = `
CREATE TABLE IF NOT EXISTS target_syncs (
 run_id INTEGER PRIMARY KEY REFERENCES runs(id),
 task_id INTEGER NOT NULL REFERENCES tasks(id),
 source TEXT NOT NULL COLLATE NOCASE,
 target TEXT NOT NULL COLLATE NOCASE,
 combined INTEGER NOT NULL CHECK(combined IN (0,1)),
 UNIQUE(task_id,source,target)
) STRICT;
CREATE TRIGGER IF NOT EXISTS sync_progress AFTER INSERT ON task_events
 WHEN new.fact='Repairing' AND EXISTS(
 SELECT 1 FROM runs WHERE task_id=new.task_id AND purpose='sync' AND ended_at IS NULL)
 BEGIN
 UPDATE task_events SET fact='Syncing' WHERE id=new.id;
 END;
PRAGMA user_version=21;`

// BeginSync reserves a single Coder run for the verified pair. Use the
// existing writer phase for controls, session binding and exit supervision.
func (s *Store) BeginSync(ctx context.Context, t Task, target, agent string, combined bool, limit int) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		recoverable := c.waiting() || c.Phase == "Blocked" && c.Reason == "merge_conflict"
		if !recoverable || c.Paused || c.Pending || c.PullRequest <= 0 || !branchName(c.Branch) || c.Branch == c.Target || !fullSHA(c.HeadSHA) || !fullSHA(target) || target == c.HeadSHA || target == c.BaselineSHA || c.RepairRounds >= limit {
			return ErrStale
		}
		prior, err := session(ctx, tx, *c, "Coder")
		if err != nil {
			return err
		}
		if prior.ID == "" || prior.Agent != agent || prior.Workspace != c.Workspace {
			return ErrStale
		}
		var id int64
		err = tx.QueryRowContext(ctx, `INSERT INTO runs(task_id,writer,role,purpose,agent,workspace,baseline_sha,pull_request)
 SELECT ?,?,'Coder','sync',?,?,?,? WHERE EXISTS(
 SELECT 1 FROM github_targets g JOIN runs r ON r.task_id=g.task_id
 JOIN run_recovery x ON x.run_id=r.id AND x.writer=r.writer AND x.exited
 WHERE g.task_id=? AND g.tip=? AND r.id=? AND r.ended_at IS NOT NULL)
 AND EXISTS(SELECT 1 FROM runs r JOIN run_recovery x ON x.run_id=r.id AND x.writer=r.writer AND x.exited
 WHERE r.id=(SELECT max(id) FROM runs WHERE task_id=? AND role='Coder' AND turns>0)
 AND r.status='verified' AND r.head_sha=? AND r.pull_request=? AND r.session_id=? AND r.turns>0)
 ON CONFLICT DO NOTHING RETURNING id`, c.ID, s.writer, agent, c.Workspace, c.HeadSHA, c.PullRequest, c.ID, target, c.RunID, c.ID, c.HeadSHA, c.PullRequest, prior.ID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `INSERT INTO target_syncs VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING RETURNING run_id`, id, c.ID, c.HeadSHA, target, combined).Scan(&c.RunID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		if err != nil {
			return err
		}
		c.Phase, c.Agent, c.RunWorkspace, c.writer = "Repairing", agent, c.Workspace, s.writer
		c.SessionID, c.Options, c.Turns, c.Reason = "", map[string]string{}, 0, ""
		c.SyncTarget, c.SyncCombined = target, combined
		return nil
	})
}
