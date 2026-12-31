package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/xiefenga/batonic/internal/workflow"
)

// A separate revision keeps consent changes from invalidating a running agent.
// A retargeted change must not regain task consent if later retargeted back.
const autoMergeSchema = `
CREATE TABLE IF NOT EXISTS task_merge_consent (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
 revision INTEGER NOT NULL CHECK(revision>0),
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 pull_request INTEGER NOT NULL,
 target TEXT NOT NULL,
 method TEXT NOT NULL,
 CHECK(enabled=0 OR (pull_request>0 AND target<>'' AND method IN ('merge','squash','rebase')))
) STRICT;
CREATE TRIGGER IF NOT EXISTS expire_task_merge_consent AFTER UPDATE ON tasks
WHEN NEW.pull_request<>OLD.pull_request OR NEW.target<>OLD.target OR NEW.cancelled
BEGIN
 UPDATE task_merge_consent SET enabled=0,revision=revision+1 WHERE task_id=NEW.id AND enabled=1;
END;
CREATE TABLE IF NOT EXISTS merge_withdrawals (
 task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 version INTEGER NOT NULL,
 attempted INTEGER NOT NULL DEFAULT 0 CHECK(attempted IN (0,1)),
 PRIMARY KEY(task_id,version)
) STRICT;
PRAGMA user_version=27;`

// AutoMergeConsent returns the persisted override and its revision. Zero
// indicates inheritance only when the query succeeds.
func (s *Store) AutoMergeConsent(ctx context.Context, task Task) (workflow.AutoMergeOverride, int64, error) {
	var off = workflow.AutoMergeOverride{Off: true}
	scope := workflow.AutoMergeScope{ProjectID: task.ProjectID, TaskID: task.ID}
	var revision int64
	var enabled bool
	err := s.db.QueryRowContext(ctx, `SELECT coalesce(c.revision,0),coalesce(c.enabled,0),coalesce(c.pull_request,0),coalesce(c.target,''),coalesce(c.method,'')
 FROM tasks t LEFT JOIN task_merge_consent c ON c.task_id=t.id
 WHERE t.id=? AND t.project_id=? AND t.issue=? AND t.version=? AND t.head_sha=? AND t.target=? AND t.pull_request=?`,
		task.ID, task.ProjectID, task.Issue, task.Version, task.HeadSHA, task.Target, task.PullRequest).Scan(&revision, &enabled, &scope.PullRequest, &scope.Target, &scope.Method)
	if errors.Is(err, sql.ErrNoRows) {
		return off, 0, ErrStale
	}
	if err != nil {
		return off, 0, err
	}
	if revision == 0 {
		return workflow.AutoMergeOverride{}, 0, nil
	}
	if !enabled {
		return off, revision, nil
	}
	return workflow.AutoMergeOverride{OptIn: &scope}, revision, nil
}

// SetAutoMergeConsent records a confirmed task decision against both the
// displayed task and consent revisions. Policy and identity checks belong
// to the trusted caller. Withdrawal remains available while disabled.
func (s *Store) SetAutoMergeConsent(ctx context.Context, task Task, revision int64, method string, enabled bool) error {
	if revision < 0 || enabled && (!fullSHA(task.HeadSHA) || task.PullRequest <= 0 || task.Target == "" ||
		(method != "merge" && method != "squash" && method != "rebase")) {
		return ErrStale
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := readTask(ctx, tx, task.ProjectID, task.Issue)
	if err != nil {
		return err
	}
	if current.ID != task.ID || current.Version != task.Version || current.HeadSHA != task.HeadSHA || current.PullRequest != task.PullRequest ||
		current.Target != task.Target || current.Branch != task.Branch || current.CoderID != task.CoderID ||
		enabled && (current.Paused || current.Revoked || current.Cancelled || current.Phase == "Done") {
		return ErrStale
	}
	// A repeated opt-in must preserve both the local queue position and
	// the revision pinned by any native reservation. Check the displayed
	// revision and enabled project inside the same transaction first.
	if enabled && revision > 0 {
		var unchanged bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM task_merge_consent WHERE task_id=? AND revision=? AND enabled=1
 AND pull_request=? AND target=? AND method=?
 AND EXISTS(SELECT 1 FROM enabled_projects WHERE project_id=?))`,
			task.ID, revision, task.PullRequest, task.Target, method, task.ProjectID).Scan(&unchanged)
		if err != nil {
			return err
		}
		if unchanged {
			return tx.Commit()
		}
	}
	if !enabled {
		method = ""
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO task_merge_consent(task_id,revision,enabled,pull_request,target,method)
 SELECT ?,?+1,?,?,?,? WHERE
 coalesce((SELECT revision FROM task_merge_consent WHERE task_id=?),0)=?
 AND (NOT ? OR EXISTS(SELECT 1 FROM enabled_projects WHERE project_id=?))
 ON CONFLICT(task_id) DO UPDATE SET revision=excluded.revision,enabled=excluded.enabled,
 pull_request=excluded.pull_request,target=excluded.target,method=excluded.method`,
		task.ID, revision, enabled, task.PullRequest, task.Target, method, task.ID, revision, enabled, task.ProjectID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrStale
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM waiting_merges WHERE task_id=? AND auto_revision IS NOT NULL", task.ID); err != nil {
		return err
	}
	if !enabled {
		if _, err := tx.ExecContext(ctx, markWithdrawal+" AND task_id=?", task.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
