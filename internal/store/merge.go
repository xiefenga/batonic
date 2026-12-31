package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/xiefenga/batonic/internal/platform"
)

const mergeSchema = `
CREATE TABLE IF NOT EXISTS merger_bindings (
 project_id INTEGER PRIMARY KEY REFERENCES projects(id),
 bot_id INTEGER NOT NULL CHECK(bot_id>0),
 app_id INTEGER NOT NULL,
 installation_id INTEGER NOT NULL,
 generation TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS merge_intents (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id),
 project_id INTEGER NOT NULL REFERENCES projects(id),
 host TEXT NOT NULL,
 repository TEXT NOT NULL,
 repository_id INTEGER NOT NULL,
 coder_id INTEGER NOT NULL,
 merger_id INTEGER NOT NULL,
 branch TEXT NOT NULL,
 version INTEGER NOT NULL,
 pull_request INTEGER NOT NULL,
 target TEXT NOT NULL,
 head TEXT NOT NULL,
 method TEXT NOT NULL CHECK(method IN ('merge','squash','rebase')),
 request_id TEXT NOT NULL DEFAULT '',
 queued INTEGER NOT NULL CHECK(queued IN (0,1)),
 state TEXT NOT NULL CHECK(state IN ('pending','queued','rejected','merged'))
) STRICT;
CREATE TRIGGER IF NOT EXISTS guard_merge BEFORE INSERT ON runs
WHEN EXISTS (SELECT 1 FROM merge_intents WHERE task_id=NEW.task_id AND state IN ('pending','queued'))
BEGIN
 SELECT RAISE(ABORT,'reconcile the merge before starting another run');
END;
PRAGMA user_version=25;`

// MergeIntent retains the original submission even if local controls change.
// Pending includes lost responses and crashes before or during submission.
type MergeIntent struct {
	TaskID, Version, PullRequest, ProjectID int64
	Host, Repository, Branch                string
	RepositoryID, CoderID, MergerID         int64
	Target, Head, State, RequestID, Method  string
	Queue                                   bool
	Automatic                               bool
	ConsentRevision                         int64
}

// ReserveMerge atomically consumes a confirmation for this task version.
// Only a definitive remote rejection permits a fresh, newer confirmation.
func (s *Store) ReserveMerge(ctx context.Context, t Task, id platform.MergeIdentity, queue bool) (Task, error) {
	return s.ReserveMergeMethod(ctx, t, id, queue, "squash")
}

// ReserveMergeMethod stores the exact method from the confirmed operation.
func (s *Store) ReserveMergeMethod(ctx context.Context, t Task, id platform.MergeIdentity, queue bool, method string) (Task, error) {
	return s.reserveMerge(ctx, t, id, queue, method, nil)
}

func (s *Store) reserveMerge(ctx context.Context, t Task, id platform.MergeIdentity, queue bool, method string, waiting *WaitingMerge) (Task, error) {
	if method != "squash" && method != "merge" && method != "rebase" {
		return Task{}, ErrStale
	}
	if err := s.MergeRegistration(ctx, t.ProjectID, id); err != nil {
		return Task{}, err
	}
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if !id.Valid() || c.CoderID != id.CoderID || c.Phase != "AwaitingMerge" || c.Paused || c.Pending || c.Revoked || c.PullRequest <= 0 || c.PullRequest != t.PullRequest || c.Target == "" || c.Target != t.Target || c.Branch != t.Branch || c.CoderID != t.CoderID || !fullSHA(c.HeadSHA) {
			return ErrStale
		}
		if err := checkWaiting(ctx, tx, *c, waiting); err != nil {
			return err
		}
		var revision sql.NullInt64
		if waiting != nil {
			revision = sql.NullInt64{Valid: waiting.Automatic, Int64: waiting.ConsentRevision}
		}
		var busy bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM merge_intents WHERE host=? AND repository_id=? AND target=? AND state IN ('pending','queued'))`, id.Host, id.RepositoryID, c.Target).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return ErrStale
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO merge_intents(task_id,version,pull_request,target,head,queued,state,project_id,host,repository,repository_id,coder_id,merger_id,branch,method,auto_revision)
 SELECT ?,?,?,?,?,?,'pending',id,host,repository,repository_id,?,?,?,?,? FROM projects WHERE id=? AND host=? AND repository=? COLLATE BINARY AND repository_id=? AND owner_id=? AND NOT EXISTS(SELECT 1 FROM runs WHERE task_id=? AND ended_at IS NULL)
 ON CONFLICT(task_id) DO UPDATE SET auto_revision=excluded.auto_revision,method=excluded.method,project_id=excluded.project_id,host=excluded.host,repository=excluded.repository,repository_id=excluded.repository_id,coder_id=excluded.coder_id,merger_id=excluded.merger_id,branch=excluded.branch,version=excluded.version,pull_request=excluded.pull_request,
 target=excluded.target,head=excluded.head,queued=excluded.queued,request_id='',state='pending'
 WHERE merge_intents.state='rejected' AND merge_intents.version<excluded.version`, c.ID, c.Version+1, c.PullRequest, c.Target, c.HeadSHA, queue, c.CoderID, id.MergerID, c.Branch, method, revision, c.ProjectID, id.Host, id.Repository, id.RepositoryID, id.OwnerID, c.ID)
		if err != nil {
			return err
		}
		return requireMergeUpdate(res)
	})
}

func requireMergeUpdate(res sql.Result) error {
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrStale
	}
	return err
}

// MergeIntent returns the latest submission for reconciliation after restart.
func (s *Store) MergeIntent(ctx context.Context, id int64) (MergeIntent, error) {
	return scanIntent(s.db.QueryRowContext(ctx, intentQuery+" WHERE task_id=?", id))
}

const intentQuery = `SELECT task_id,version,pull_request,target,head,queued,state,request_id,project_id,host,repository,repository_id,coder_id,merger_id,branch,method,auto_revision FROM merge_intents`

func scanIntent(row interface{ Scan(...any) error }) (MergeIntent, error) {
	var m MergeIntent
	var revision sql.NullInt64
	err := row.Scan(&m.TaskID, &m.Version, &m.PullRequest, &m.Target, &m.Head, &m.Queue, &m.State, &m.RequestID, &m.ProjectID, &m.Host, &m.Repository, &m.RepositoryID, &m.CoderID, &m.MergerID, &m.Branch, &m.Method, &revision)
	m.Automatic, m.ConsentRevision = revision.Valid, revision.Int64
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// MergeTargets returns original target branches with pending work. Never
// derive recovery scope from today's task branch, phase or control flags.
func (s *Store) MergeTargets(ctx context.Context, projectID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT target FROM waiting_merges WHERE project_id=?
 UNION SELECT target FROM merge_intents WHERE project_id=? AND state IN ('pending','queued')
 ORDER BY target`, projectID, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var targets []string
	for rows.Next() {
		var target string
		if err := rows.Scan(&target); err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	return targets, rows.Err()
}

// UnresolvedMerges lists the original reservations even when a task is
// paused, cancelled or tracking a different revision.
func (s *Store) UnresolvedMerges(ctx context.Context, projectID int64, target string) ([]MergeIntent, error) {
	if projectID <= 0 || target == "" {
		return nil, ErrStale
	}
	rows, err := s.db.QueryContext(ctx, intentQuery+" WHERE project_id=? AND target=? AND state IN ('pending','queued') ORDER BY task_id", projectID, target)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var all []MergeIntent
	for rows.Next() {
		m, err := scanIntent(rows)
		if err != nil {
			return nil, err
		}
		all = append(all, m)
	}
	return all, rows.Err()
}

// ObserveMerge applies a definitive remote observation once. Task completion
// and issue state remain the responsibility of normal remote tracking.
func (s *Store) ObserveMerge(ctx context.Context, m MergeIntent, receipt platform.MergeReceipt) error {
	if receipt.Queued && receipt.Rejected || m.RequestID != "" && m.RequestID != receipt.ID {
		return ErrStale
	}
	state := "pending"
	switch {
	case receipt.Rejected:
		state = "rejected"
	case receipt.Queued && m.Queue:
		state = "queued"
	case !m.Queue || receipt.ID == "" || m.State != "pending":
		return ErrStale
	}
	return s.updateIntent(ctx, m, state, receipt.ID)
}

// RetireMerge records a verified original merge independently of the task's
// current revision and controls. Only normal tracking may complete the task.
func (s *Store) RetireMerge(ctx context.Context, m MergeIntent) error {
	return s.updateIntent(ctx, m, "merged", m.RequestID)
}

func (s *Store) updateIntent(ctx context.Context, m MergeIntent, state, requestID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE merge_intents SET state=?,request_id=?
 WHERE task_id=? AND version=? AND pull_request=? AND target=? AND head=? AND queued=? AND state=? AND request_id=?
 AND project_id=? AND host=? AND repository=? AND repository_id=? AND coder_id=? AND merger_id=? AND branch=? AND method=? AND auto_revision IS ?
 AND state IN ('pending','queued')`, state, requestID, m.TaskID, m.Version, m.PullRequest, m.Target, m.Head, m.Queue, m.State, m.RequestID,
		m.ProjectID, m.Host, m.Repository, m.RepositoryID, m.CoderID, m.MergerID, m.Branch, m.Method, sql.NullInt64{Valid: m.Automatic, Int64: m.ConsentRevision})
	if err != nil {
		return err
	}
	return requireMergeUpdate(res)
}

// MergeRegistration checks the live owner, repository and agent bindings.
func (s *Store) MergeRegistration(ctx context.Context, projectID int64, id platform.MergeIdentity) error {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects p
 LEFT JOIN gitlab_bots g ON g.project_id=p.id
 LEFT JOIN project_apps c ON c.project_id=p.id AND c.role='Coder'
 LEFT JOIN project_apps r ON r.project_id=p.id AND r.role='Reviewer'
 WHERE p.id=? AND p.host=? AND p.repository=? COLLATE BINARY AND p.repository_id=? AND p.owner_id=?
 AND coalesce(g.coder_id,c.bot_id)=? AND coalesce(g.reviewer_id,r.bot_id)=?)`, projectID, id.Host, id.Repository, id.RepositoryID, id.OwnerID, id.CoderID, id.ReviewerID).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok || !id.Valid() {
		return ErrStale
	}
	return nil
}

// MergerBinding contains no secret. GitLab uses zero App and installation IDs.
type MergerBinding struct {
	BotID, AppID, InstallationID int64
	Generation                   string
}

// Merger returns the credential generation selected for one project.
func (s *Store) Merger(ctx context.Context, projectID int64) (MergerBinding, error) {
	var b MergerBinding
	err := s.db.QueryRowContext(ctx, "SELECT bot_id,app_id,installation_id,generation FROM merger_bindings WHERE project_id=?", projectID).Scan(&b.BotID, &b.AppID, &b.InstallationID, &b.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

// BindMerger selects a verified generation without allowing a replacement
// actor to inherit a pending operation. Concurrent rotations cannot overwrite.
func (s *Store) BindMerger(ctx context.Context, projectID int64, id platform.MergeIdentity, b MergerBinding, previous string) error {
	if b.BotID != id.MergerID || b.Generation == "" || b.Generation == previous {
		return ErrStale
	}
	if err := s.MergeRegistration(ctx, projectID, id); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO merger_bindings(project_id,bot_id,app_id,installation_id,generation)
 SELECT ?,?,?,?,? WHERE coalesce((SELECT generation FROM merger_bindings WHERE project_id=?),'')=?
 AND NOT EXISTS(SELECT 1 FROM merge_intents WHERE project_id=? AND state IN ('pending','queued') AND merger_id<>?)
 ON CONFLICT(project_id) DO UPDATE SET bot_id=excluded.bot_id,app_id=excluded.app_id,installation_id=excluded.installation_id,generation=excluded.generation`, projectID, b.BotID, b.AppID, b.InstallationID, b.Generation, projectID, previous, projectID, b.BotID)
	if err != nil {
		return err
	}
	return requireMergeUpdate(res)
}

// MergeIdle verifies that no run is active, including one awaiting exit proof.
func (s *Store) MergeIdle(ctx context.Context, taskID int64) (bool, error) {
	var idle bool
	err := s.db.QueryRowContext(ctx, "SELECT NOT EXISTS(SELECT 1 FROM runs WHERE task_id=? AND ended_at IS NULL)", taskID).Scan(&idle)
	return idle, err
}

// MergeProjectPath resolves the original project even for read-only recovery
// after polling is disabled.
func (s *Store) MergeProjectPath(ctx context.Context, projectID int64) (string, error) {
	var path string
	err := s.db.QueryRowContext(ctx, "SELECT path FROM projects WHERE id=?", projectID).Scan(&path)
	return path, err
}
