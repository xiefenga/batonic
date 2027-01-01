package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/xiefenga/batonic/internal/platform"
)

// The same task update that reserves the submitted intent consumes the waiting
// request. Changes to task controls or revision also invalidate confirmation.
const waitingMergeSchema = `
CREATE TABLE IF NOT EXISTS waiting_merges (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
 project_id INTEGER NOT NULL REFERENCES projects(id),
 issue INTEGER NOT NULL,
 version INTEGER NOT NULL,
 host TEXT NOT NULL, repository TEXT NOT NULL, repository_id INTEGER NOT NULL,
 owner_id INTEGER NOT NULL, coder_id INTEGER NOT NULL, reviewer_id INTEGER NOT NULL, merger_id INTEGER NOT NULL,
 pull_request INTEGER NOT NULL, branch TEXT NOT NULL, head TEXT NOT NULL,
 target TEXT NOT NULL, target_sha TEXT NOT NULL,
 generation TEXT NOT NULL, method TEXT NOT NULL, native INTEGER NOT NULL CHECK(native IN (0,1)),
 UNIQUE(host,repository_id,pull_request)
) STRICT;
CREATE INDEX IF NOT EXISTS waiting_by_target ON waiting_merges(project_id,target,issue);
CREATE TRIGGER IF NOT EXISTS invalidate_waiting_merge AFTER UPDATE ON tasks
WHEN NEW.version<>OLD.version OR NEW.paused OR NEW.cancelled OR NEW.phase!='AwaitingMerge'
 OR NEW.target<>OLD.target OR NEW.head_sha<>OLD.head_sha OR NEW.branch<>OLD.branch OR NEW.pull_request<>OLD.pull_request
BEGIN
 DELETE FROM waiting_merges WHERE task_id=NEW.id;
END;
CREATE TRIGGER IF NOT EXISTS expire_merger_generation AFTER UPDATE OF generation ON merger_bindings
WHEN OLD.generation<>NEW.generation
BEGIN
 UPDATE tasks SET version=version+1 WHERE id IN (SELECT task_id FROM waiting_merges WHERE project_id=NEW.project_id);
END;
PRAGMA user_version=26;`

// WaitingMerge is an explicitly requested operation, never evidence of readiness.
type WaitingMerge struct {
	TaskID, Issue, Version int64
	TargetSHA, Generation  string
	Automatic              bool
	ConsentRevision        int64
	Write                  platform.MergeWrite
}

// WaitForMerge records the confirmed operation only while its task is current.
func (s *Store) WaitForMerge(ctx context.Context, t Task, w platform.MergeWrite, targetSHA, generation string) error {
	return s.waitForMerge(ctx, t, w, targetSHA, generation, sql.NullInt64{})
}

// WaitForAutomaticMerge binds inherited (zero) or task-specific consent.
func (s *Store) WaitForAutomaticMerge(ctx context.Context, t Task, w platform.MergeWrite, targetSHA, generation string, revision int64) error {
	if revision < 0 {
		return ErrStale
	}
	return s.waitForMerge(ctx, t, w, targetSHA, generation, sql.NullInt64{Valid: true, Int64: revision})
}

func (s *Store) waitForMerge(ctx context.Context, t Task, w platform.MergeWrite, targetSHA, generation string, revision sql.NullInt64) error {
	id, p := w.Identity, w.PullRequest
	if generation == "" || !w.Valid() || !fullSHA(targetSHA) || strings.Trim(targetSHA, "0") == "" || t.CoderID != id.CoderID || t.Paused || t.Cancelled || t.Revoked || t.Pending || t.Phase != "AwaitingMerge" || p != (platform.PullRequest{Number: t.PullRequest, Branch: t.Branch, Target: t.Target, HeadSHA: t.HeadSHA}) {
		return ErrStale
	}
	if err := s.MergeRegistration(ctx, t.ProjectID, id); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO waiting_merges(task_id,project_id,issue,version,host,repository,repository_id,owner_id,coder_id,reviewer_id,merger_id,pull_request,branch,head,target,target_sha,generation,method,native,auto_revision)
 SELECT id,project_id,issue,version,?,?,?,?,?,?,?,pull_request,branch,head_sha,target,?,?,?,?,?
 FROM tasks WHERE id=? AND project_id=? AND issue=? AND version=? AND coder_id=? AND phase='AwaitingMerge'
 AND EXISTS(SELECT 1 FROM merger_bindings b WHERE b.project_id=tasks.project_id AND b.bot_id=? AND b.generation=?)
 AND NOT paused AND NOT cancelled AND pull_request=? AND branch=? AND head_sha=? AND target=?
 AND NOT EXISTS(SELECT 1 FROM runs WHERE task_id=? AND ended_at IS NULL)
 AND NOT EXISTS(SELECT 1 FROM merge_intents WHERE task_id=? AND state!='rejected')
 AND (? IS NULL OR (EXISTS(SELECT 1 FROM enabled_projects WHERE project_id=tasks.project_id)
 AND coalesce((SELECT revision FROM task_merge_consent WHERE task_id=tasks.id),0)=?
 AND NOT EXISTS(SELECT 1 FROM task_merge_consent c WHERE c.task_id=tasks.id AND
 (c.enabled=0 OR c.pull_request<>tasks.pull_request OR c.target<>tasks.target OR c.method<>?))))
 ON CONFLICT DO NOTHING`, id.Host, id.Repository, id.RepositoryID, id.OwnerID, id.CoderID, id.ReviewerID, id.MergerID, targetSHA, generation, w.Method, w.Queue, revision, t.ID, t.ProjectID, t.Issue, t.Version, t.CoderID, id.MergerID, generation, p.Number, p.Branch, p.HeadSHA, p.Target, t.ID, t.ID, revision, revision, w.Method)
	if err != nil {
		return err
	}
	return requireMergeUpdate(result)
}

// WaitingMerges loads a target's confirmations without consuming them.
func (s *Store) WaitingMerges(ctx context.Context, projectID int64, target string) ([]WaitingMerge, error) {
	rows, err := s.db.QueryContext(ctx, waitingQuery+` WHERE project_id=? AND target=? ORDER BY issue`, projectID, target)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []WaitingMerge
	for rows.Next() {
		m, err := scanWaiting(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

const waitingQuery = `SELECT task_id,issue,version,host,repository,repository_id,owner_id,coder_id,reviewer_id,merger_id,pull_request,branch,head,target,target_sha,generation,method,native,auto_revision
 FROM waiting_merges`

func scanWaiting(row interface{ Scan(...any) error }) (WaitingMerge, error) {
	var m WaitingMerge
	var revision sql.NullInt64
	id, p := &m.Write.Identity, &m.Write.PullRequest
	if err := row.Scan(&m.TaskID, &m.Issue, &m.Version, &id.Host, &id.Repository, &id.RepositoryID, &id.OwnerID, &id.CoderID, &id.ReviewerID, &id.MergerID, &p.Number, &p.Branch, &p.HeadSHA, &p.Target, &m.TargetSHA, &m.Generation, &m.Write.Method, &m.Write.Queue, &revision); err != nil {
		return WaitingMerge{}, err
	}

	m.Automatic, m.ConsentRevision = revision.Valid, revision.Int64
	return m, nil
}

// WithdrawWaitingMerge invalidates the accepted task version atomically with
// removal. An already submitted intent must instead be reconciled remotely.
func (s *Store) WithdrawWaitingMerge(ctx context.Context, t Task, expected WaitingMerge) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, current *Task) error {
		return checkWaiting(ctx, tx, *current, &expected)
	})
}

func checkWaiting(ctx context.Context, tx *sql.Tx, t Task, expected *WaitingMerge) error {
	saved, err := scanWaiting(tx.QueryRowContext(ctx, waitingQuery+" WHERE project_id=? AND task_id=?", t.ProjectID, t.ID))
	if errors.Is(err, sql.ErrNoRows) {
		if expected == nil {
			return nil
		}
		return ErrStale
	}
	if err != nil {
		return err
	}
	if expected == nil || saved != *expected || saved.Version != t.Version || saved.Issue != t.Issue {
		return ErrStale
	}
	return nil
}

// ReserveWaitingMerge consumes exactly the persisted operation. Withdrawal,
// retargeting and replayed snapshots cannot claim a replacement request.
func (s *Store) ReserveWaitingMerge(ctx context.Context, t Task, m WaitingMerge) (Task, error) {
	w := m.Write
	if !w.Valid() || w.PullRequest != (platform.PullRequest{Number: t.PullRequest, Branch: t.Branch, Target: t.Target, HeadSHA: t.HeadSHA}) {
		return Task{}, ErrStale
	}
	return s.reserveMerge(ctx, t, w.Identity, w.Queue, w.Method, &m)
}
