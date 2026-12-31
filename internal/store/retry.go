package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const retrySchema = `
CREATE TABLE IF NOT EXISTS read_retries (
 project_id INTEGER NOT NULL REFERENCES projects(id),
 issue INTEGER NOT NULL,
 task_id INTEGER NOT NULL,
 version INTEGER NOT NULL,
 head TEXT NOT NULL,
 stage TEXT NOT NULL CHECK(stage IN ('discovery','dependencies','baseline','trigger','revision','ci','mergeability')),
 reason TEXT NOT NULL CHECK(reason IN ('temporary','rate_limit','ci_infrastructure','mergeability_pending')),
 attempt INTEGER NOT NULL CHECK(attempt>=0),
 due INTEGER NOT NULL,
 PRIMARY KEY(project_id,issue,task_id)
) STRICT;
CREATE TRIGGER IF NOT EXISTS invalidate_read_retry AFTER UPDATE ON tasks
WHEN NEW.version != OLD.version OR NEW.head_sha != OLD.head_sha OR NEW.paused OR NEW.cancelled
BEGIN
 DELETE FROM read_retries WHERE project_id=OLD.project_id AND issue=OLD.issue AND task_id=OLD.id;
END;
PRAGMA user_version=16;`

// Retry binds a pending read to a task snapshot. Task ID zero denotes discovery.
type Retry struct {
	ProviderUntil                     int64 // Earliest permitted read, in Unix nanoseconds.
	ProjectID, Issue, TaskID, Version int64
	Head, Stage, Reason               string
	Attempt, Limit                    int
	Worker, Advanced                  bool
	Due                               time.Time
}

// ReadRetry returns a zero schedule when there is no matching observation.
func (s *Store) ReadRetry(ctx context.Context, key Retry) (Retry, error) {
	var due int64
	err := s.db.QueryRowContext(ctx, `SELECT stage,reason,attempt,due,budget,worker,advanced,provider_until FROM read_retries WHERE
 project_id=? AND issue=? AND task_id=? AND version=? AND head=?`, key.ProjectID, key.Issue, key.TaskID, key.Version, key.Head).Scan(&key.Stage, &key.Reason, &key.Attempt, &due, &key.Limit, &key.Worker, &key.Advanced, &key.ProviderUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return Retry{}, nil
	}
	key.Due = time.Unix(0, due)
	return key, err
}

// SaveRetry atomically rejects a stale observation, including a concurrent pause.
func (s *Store) SaveRetry(ctx context.Context, r Retry) error {
	res, err := s.db.ExecContext(ctx, `INSERT INTO read_retries
 SELECT ?,?,?,?,?,?,?,?,?,?,?,0,? WHERE ?=0 OR EXISTS(
 SELECT 1 FROM tasks WHERE id=? AND project_id=? AND issue=? AND version=? AND head_sha=? AND paused=0 AND cancelled=0)
 ON CONFLICT(project_id,issue,task_id) DO UPDATE SET
 stage=excluded.stage,reason=excluded.reason,attempt=excluded.attempt,due=excluded.due,worker=excluded.worker,budget=excluded.budget,provider_until=excluded.provider_until
 WHERE read_retries.attempt<=excluded.attempt`, r.ProjectID, r.Issue, r.TaskID, r.Version, r.Head, r.Stage, r.Reason, r.Attempt, r.Due.UnixNano(), r.Limit, r.Worker, r.ProviderUntil,
		r.TaskID, r.TaskID, r.ProjectID, r.Issue, r.Version, r.Head)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrStale
	}
	return err
}

// ClearRetry removes only the schedule consumed by this read.
func (s *Store) ClearRetry(ctx context.Context, r Retry) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM read_retries WHERE project_id=? AND issue=? AND task_id=? AND version=? AND head=? AND attempt=? AND due=?`, r.ProjectID, r.Issue, r.TaskID, r.Version, r.Head, r.Attempt, r.Due.UnixNano())
	return err
}
