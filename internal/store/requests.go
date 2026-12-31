package store

import (
	"context"
	"database/sql"
	"time"
)

func migrateRequests(ctx context.Context, tx *sql.Tx) error {
	// Preview databases can already contain the read schedule.
	var extended bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('read_retries') WHERE name='worker')").Scan(&extended); err != nil {
		return err
	}
	if !extended {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE read_retries ADD COLUMN budget INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE read_retries ADD COLUMN worker INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE read_retries ADD COLUMN advanced INTEGER NOT NULL DEFAULT 0;
 UPDATE read_retries SET worker=1 WHERE stage='baseline';`); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS retry_requests(
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id), version INTEGER NOT NULL,
 step TEXT NOT NULL,budget INTEGER NOT NULL) STRICT;
 CREATE TRIGGER IF NOT EXISTS retire_request AFTER UPDATE ON tasks BEGIN
 DELETE FROM retry_requests WHERE task_id=NEW.id AND version!=NEW.version;
 END;
 PRAGMA user_version=19;`)
	return err
}

// QueueRetry rotates the admission key and binds the request to the new snapshot.
func (s *Store) QueueRetry(ctx context.Context, t Task, step string, limit int) error {
	_, err := s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Paused || c.Phase != "Blocked" || c.RetryStep != "" || step == "" {
			return ErrStale
		}
		var allowed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM enabled_projects WHERE project_id=?) AND NOT EXISTS(SELECT 1 FROM read_retries WHERE task_id=?)`, c.ProjectID, c.ID).Scan(&allowed); err != nil || !allowed {
			return ErrStale
		}
		if err := carryFetch(ctx, tx, *c); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO retry_requests VALUES(?,?,?,?)", c.ID, c.Version+1, step, limit)
		return err
	})
	return err
}

func carryFetch(ctx context.Context, tx *sql.Tx, t Task) error {
	if t.FetchDue == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, "UPDATE fetch_failures SET version=? WHERE run_id=? AND version=?", t.Version+1, t.RunID, t.Version)
	return err
}

// FinishRetry retires an unchanged request. A reservation or control change
// already consumed it. Verification only restores ordinary observation.
func (s *Store) FinishRetry(ctx context.Context, t Task, verify bool) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Paused || c.RetryStep == "" || c.RetryStep != t.RetryStep {
			return ErrStale
		}
		if verify {
			if c.RetryStep != "verify" || !verified(ctx, tx, *c) || c.PullRequest == 0 {
				return ErrStale
			}
			c.Phase, c.Reason = "Reviewing", ""
		}
		return carryFetch(ctx, tx, *c)
	})
}

// AdvanceRead spends one early wake without changing the attempt or owner.
func (s *Store) AdvanceRead(ctx context.Context, r Retry, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE read_retries SET advanced=1,due=min(due,?) WHERE provider_until<=? AND task_id=? AND version=? AND head=? AND attempt=? AND due=? AND advanced=0 AND project_id IN (SELECT project_id FROM enabled_projects)`, now.UnixNano(), now.UnixNano(), r.TaskID, r.Version, r.Head, r.Attempt, r.Due.UnixNano())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrStale
	}
	return nil
}

// FinishRead invalidates a spent key even when a successful observation
// leaves the same block in place. A replay cannot become a new recovery.
func (s *Store) FinishRead(ctx context.Context, r Retry) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET version=version+1 WHERE id=? AND version=? AND EXISTS(
 SELECT 1 FROM read_retries WHERE task_id=tasks.id AND advanced=1 AND attempt=?)`, r.TaskID, r.Version, r.Attempt); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM read_retries WHERE task_id=? AND version=? AND attempt=?", r.TaskID, r.Version, r.Attempt); err != nil {
		return err
	}
	return tx.Commit()
}

func verified(ctx context.Context, db reader, t Task) bool {
	var ok bool
	err := db.QueryRowContext(ctx, "SELECT status='verified' AND ended_at IS NOT NULL AND head_sha=? AND pull_request=? FROM runs WHERE task_id=? AND id=?", t.HeadSHA, t.PullRequest, t.ID, t.RunID).Scan(&ok)
	return err == nil && ok
}

// Verified reports whether the last run completed on the linked revision.
func (s *Store) Verified(ctx context.Context, t Task) bool { return verified(ctx, s.db, t) }

// Older schedules store only the later of two deadlines. Keep the entire
// wait for those rows, as the provider portion cannot be reconstructed.
func migrateProviderDeadlines(ctx context.Context, tx *sql.Tx) error {
	for _, schedule := range []struct{ table, deadline string }{
		{"read_retries", "due"}, {"fetch_failures", "due*1000000"},
	} {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name='provider_until')", schedule.table).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		if _, err := tx.ExecContext(ctx, "ALTER TABLE "+schedule.table+" ADD COLUMN provider_until INTEGER NOT NULL DEFAULT 0; UPDATE "+schedule.table+" SET provider_until="+schedule.deadline); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "PRAGMA user_version=20")
	return err
}
