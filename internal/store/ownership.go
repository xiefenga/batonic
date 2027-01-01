package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
)

const ownershipSchema = `CREATE TABLE IF NOT EXISTS run_owners (
 run_id INTEGER PRIMARY KEY REFERENCES runs(id),
 writer TEXT NOT NULL,
 tree TEXT NOT NULL,
 target TEXT NOT NULL,
 write_access INTEGER NOT NULL DEFAULT 0,
 orphan INTEGER NOT NULL DEFAULT 0,
 revoked INTEGER NOT NULL DEFAULT 0,
 activity INTEGER NOT NULL DEFAULT (unixepoch())
) STRICT;
CREATE TABLE IF NOT EXISTS daemon_starts (
 writer TEXT PRIMARY KEY,
 started INTEGER NOT NULL DEFAULT (unixepoch()),
 stopped INTEGER
) STRICT;
PRAGMA user_version=28;`

func migrateOwnership(ctx context.Context, tx *sql.Tx) error {
	// The ID-only preview identifies a run but cannot establish ownership.
	// Preserve its IDs without binding them to a writer or claiming activity.
	var idsOnly bool
	if err := tx.QueryRowContext(ctx, `SELECT count(*)=1 AND max(name)='run_id'
 FROM pragma_table_info('run_owners')`).Scan(&idsOnly); err != nil {
		return err
	}
	if idsOnly {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE run_owners RENAME TO preview_run_ids"); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, ownershipSchema); err != nil {
		return err
	}
	if idsOnly {
		_, err := tx.ExecContext(ctx, `INSERT INTO run_owners(run_id,writer,tree,target,activity)
 SELECT run_id,'','','',0 FROM preview_run_ids;
 DROP TABLE preview_run_ids;`)
		return err
	}
	return nil
}

// RecordTree binds one supervisor's group or job to the reservation before
// initialization. Losing the process before this commit leaves no exit proof.
func (s *Store) RecordTree(ctx context.Context, t Task, key string) error {
	if key == "" || !s.owns(&t) {
		return ErrStale
	}
	var id int64
	return s.db.QueryRowContext(ctx, `INSERT INTO run_owners(run_id,writer,tree,target)
 SELECT r.id,r.writer,?,CASE WHEN r.purpose='resume_repair' THEN
 (SELECT target FROM run_owners WHERE run_id=(SELECT max(id) FROM runs WHERE task_id=r.task_id AND id<r.id))
 ELSE coalesce(g.tip,?) END FROM runs r JOIN tasks t ON t.id=r.task_id
 LEFT JOIN github_targets g ON g.task_id=t.id
 WHERE r.id=? AND r.writer=? AND t.id=? AND t.version=? AND r.status='running'
 AND r.reason='' AND NOT t.cancelled AND NOT t.paused RETURNING run_id`,
		key, t.BaselineSHA, t.RunID, s.writer, t.ID, t.Version).Scan(&id)
}

// RecoverOwners requires the exclusive polling lock. Probe outside SQLite.
// A still-populated group, inaccessible job or missing binding never grants
// permission to replace the writer. Revisit quarantines on the next startup.
func (s *Store) RecoverOwners(ctx context.Context, empty func(string) bool) error {
	rows, err := s.db.QueryContext(ctx, `SELECT r.id,r.writer,coalesce(o.tree,''),t.version,t.id,coalesce(x.exited,0)
 FROM runs r JOIN tasks t ON t.id=r.task_id
 LEFT JOIN run_owners o ON o.run_id=r.id AND o.writer=r.writer
 LEFT JOIN run_recovery x ON x.run_id=r.id AND x.writer=r.writer
 WHERE r.writer<>? AND (
 (r.status='running' AND r.ended_at IS NULL AND (o.run_id IS NOT NULL OR NOT coalesce(x.exited,0)))
 OR (r.reason='termination_unconfirmed' AND t.reason=r.reason AND o.tree IS NOT NULL AND NOT coalesce(x.exited,0)))
 AND r.id=(SELECT max(id) FROM runs WHERE task_id=t.id)`, s.writer)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type owner struct {
		run           int64
		writer, key   string
		version, task int64
		certified     bool
	}
	var pending []owner
	for rows.Next() {
		var o owner
		if err := rows.Scan(&o.run, &o.writer, &o.key, &o.version, &o.task, &o.certified); err != nil {
			return err
		}
		pending = append(pending, o)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, o := range pending {
		// ConfirmExit can commit before EndRun or Finish. The matching
		// certificate proves exit even if the group ID has since been reused.
		exited := o.certified || o.key != "" && empty(o.key)
		if err := s.sealOrphan(ctx, o.task, o.version, o.run, o.writer, exited); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) sealOrphan(ctx context.Context, task, version, run int64, writer string, exited bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `UPDATE run_owners SET orphan=1,revoked=revoked OR EXISTS(SELECT 1 FROM runs WHERE id=? AND reason='authorization') WHERE run_id=? AND writer=?`, run, run, writer); err != nil {
		return err
	}
	if exited {
		if _, err = tx.ExecContext(ctx, `INSERT INTO run_recovery(run_id,writer,exited) VALUES(?,?,1)
 ON CONFLICT(run_id) DO UPDATE SET exited=1 WHERE writer=excluded.writer`, run, writer); err != nil {
			return err
		}
		if err = recoverControlled(ctx, tx); err != nil {
			return err
		}
	}
	reason := "termination_unconfirmed"
	if exited {
		reason = "interrupted"
	}
	res, err := tx.ExecContext(ctx, `UPDATE tasks SET phase='Blocked',version=version+1,
 reason=CASE WHEN ? AND EXISTS(SELECT 1 FROM run_owners WHERE run_id=? AND revoked) THEN 'authorization'
 WHEN ? AND EXISTS(SELECT 1 FROM run_owners WHERE run_id=? AND write_access) THEN 'uncertain' ELSE ? END
 WHERE id=? AND version=?
 AND ((NOT paused AND NOT cancelled AND phase IN ('Coding','Repairing','RunningReview'))
 OR (? AND phase='Blocked' AND reason='termination_unconfirmed'))
 AND ?=(SELECT max(id) FROM runs WHERE task_id=tasks.id)`, exited, run, exited, run, reason, task, version, exited, run)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		if _, err = tx.ExecContext(ctx, `UPDATE runs SET status=CASE WHEN (SELECT cancelled FROM tasks WHERE id=runs.task_id) THEN 'cancelled' ELSE 'blocked' END,
 head_sha=(SELECT head_sha FROM tasks WHERE id=runs.task_id),reason=(SELECT reason FROM tasks WHERE id=?),ended_at=coalesce(ended_at,unixepoch())
 WHERE id=? AND writer=?`, task, run, writer); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RepairTarget returns the target pinned by the original supervisor.
func (s *Store) RepairTarget(ctx context.Context, t Task) (string, error) {
	var tip string
	err := s.db.QueryRowContext(ctx, "SELECT target FROM run_owners WHERE run_id=? AND writer=? AND NOT write_access AND NOT revoked", t.RunID, t.writer).Scan(&tip)
	return tip, err
}

// ResumeRepair copies the exact binding into a new audit entry, without
// allocating a second repair on this revision.
func (s *Store) ResumeRepair(ctx context.Context, t Task, tip string) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Phase != "Blocked" || c.Reason != "interrupted" || c.Paused || c.Revoked || c.SessionID == "" || c.SessionID != t.SessionID || !maps.Equal(c.Options, t.Options) || c.RunWorkspace != c.Workspace || c.RepairRounds < 1 || c.PullRequest <= 0 || !fullSHA(tip) {
			return ErrStale
		}
		proof, err := readRecovery(ctx, tx, *c)
		if err != nil || !proof.Exited || !proof.IsRepair() || c.Turns == 0 && proof.Purpose != "resume_repair" || proof.Baseline != c.HeadSHA || proof.PullRequest != c.PullRequest || proof.Role != "Coder" {
			return ErrStale
		}
		err = tx.QueryRowContext(ctx, `INSERT INTO runs(task_id,writer,role,purpose,agent,baseline_sha,workspace,pull_request,session_id,options)
 SELECT task_id,?,role,'resume_repair',agent,baseline_sha,workspace,pull_request,session_id,options FROM runs r
 JOIN run_owners o ON o.run_id=r.id AND o.writer=r.writer
 WHERE r.id=? AND r.status='blocked' AND r.reason='interrupted' AND r.ended_at IS NOT NULL AND o.target=? AND NOT o.write_access AND NOT o.revoked
 AND o.target=coalesce((SELECT tip FROM github_targets WHERE task_id=r.task_id),?)
 RETURNING id`, s.writer, c.RunID, tip, c.BaselineSHA).Scan(&c.RunID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		c.Phase, c.Reason, c.writer, c.Turns = "Repairing", "", s.writer, 0
		return err
	})
}

// StartDaemon records the instance under the account lock. An absent stop
// record cannot distinguish a hard kill, power loss or failed final write.
func (s *Store) StartDaemon(ctx context.Context, supervised bool) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var recent int
	var unclean bool
	err = tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE stopped IS NULL AND started>unixepoch()-300),
 coalesce((SELECT stopped IS NULL FROM daemon_starts ORDER BY rowid DESC LIMIT 1),0) FROM daemon_starts`).Scan(&recent, &unclean)
	if err != nil {
		return false, err
	}
	if supervised && recent >= 3 {
		return true, ErrStale
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM daemon_starts WHERE started<=unixepoch()-300"); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO daemon_starts(writer) VALUES(?)", s.writer); err != nil {
		return false, err
	}
	return unclean, tx.Commit()
}

// StopDaemon records completion after all workers have joined.
func (s *Store) StopDaemon(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "UPDATE daemon_starts SET stopped=unixepoch() WHERE writer=?", s.writer)
	return err
}

// RecordWriteAccess fences a potentially outstanding publication
// before releasing credentials. A missing remote effect is not a receipt.
func (s *Store) RecordWriteAccess(ctx context.Context, t Task) error {
	_, err := s.db.ExecContext(ctx, "UPDATE run_owners SET write_access=1,activity=unixepoch() WHERE run_id=? AND writer=?", t.RunID, s.writer)
	return err
}
