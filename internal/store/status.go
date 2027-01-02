package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// TaskStatus contains local progress without credentials, session options or writer metadata.
// RunID is zero if no run has started.
type TaskStatus struct {
	GrantStatus
	LastActivity                                          int64
	ResumeRepair                                          bool
	MergeState                                            string
	FetchCategory                                         string
	FetchDue                                              int64 // Automatic retry time in Unix milliseconds.
	FetchProviderUntil                                    int64 // Provider lower bound in Unix nanoseconds.
	FetchAttempt                                          int
	Mergeability                                          string
	ReviewUnknown, CIUnknown, MergeUnknown                bool
	Title, Review, CIDetail                               string
	Passed, Total                                         int
	HasFailure                                            bool
	Events                                                []StatusEvent
	HeadSHA, Target, Activity                             string
	ID, ProjectID, EndedAt                                int64
	Host, Repository, Phase, CIState, Reason              string
	Issue, PullRequest, RepairRounds                      int64
	RetryRun                                              bool
	GitLab, Paused, Cancelled, RetryRepair, ResumeSession bool
	RunID, StartedAt, Version                             int64
	Role, Agent, Status, Revision                         string
	Workspace, CoderSession, ReviewerSession              string
}

// StatusEvent is a local observation in Unix seconds.
type StatusEvent struct {
	At   int64
	Fact string
}

// ReadStatus reads an existing database without opening a writer or migrating.
// A positive issue selects detailed matches across projects, including finished work.
func ReadStatus(ctx context.Context, home string, all bool, issue int64) ([]TaskStatus, error) {
	if issue < 0 {
		return nil, errors.New("invalid status parameters")
	}
	var tasks []TaskStatus
	err := readSnapshot(ctx, home, func(tx *sql.Tx, version int) error {
		var err error
		tasks, err = taskStatuses(ctx, tx, version, all, issue, issue > 0)
		return err
	})
	return tasks, err
}

func readSnapshot(ctx context.Context, home string, read func(*sql.Tx, int) error) error {
	if !filepath.IsAbs(home) {
		return errors.New("invalid status parameters")
	}
	path := filepath.Join(home, "batonic.db")
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("cannot access batonic.db")
	}
	db, err := sql.Open("sqlite", databaseURL(path, "mode=ro&_pragma=busy_timeout(5000)"))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	version, err := schemaVersion(ctx, tx)
	if err != nil || version < 8 || version > currentSchemaVersion {
		return errors.New("cannot read current batonic.db schema")
	}
	return read(tx, version)
}

func taskStatuses(ctx context.Context, db *sql.Tx, version int, all bool, issue int64, details bool) ([]TaskStatus, error) {
	// Older read-only snapshots have no supervisor exit certificates.
	recoveryFlags := "0,0"
	if version >= 10 {
		recoveryFlags = `EXISTS(SELECT 1 FROM run_recovery x WHERE x.run_id=r.id AND x.writer=r.writer AND x.exited=1 AND x.observed=0
 AND r.purpose IN ('repair','retry_repair') AND r.turns=0 AND r.session_id='' AND r.ended_at IS NOT NULL AND r.reason=t.reason
 AND r.reason IN ('session','startup_resume_session','startup_resume_launch')),
 EXISTS(SELECT 1 FROM run_recovery x WHERE x.run_id=r.id AND x.writer=r.writer AND x.exited=1 AND x.observed=0
 AND r.turns=0 AND r.session_id<>'' AND r.ended_at IS NOT NULL AND r.reason=t.reason AND r.reason='interrupted'
 AND r.purpose IN ('implementation','retry_coding','repair','retry_repair','review','retry_review','retry_fresh_review'))`
	}
	fields, join := "'','',0,0,0,t.ci_state,'[]'", ""
	if version >= 13 {
		join = ` LEFT JOIN task_display d ON d.task_id=t.id
 LEFT JOIN project_apps v ON v.project_id=t.project_id AND v.role='Reviewer'`
		// Display observations can precede ObserveCI. Disappearing checks
		// remain inconclusive until the workflow confirms absence.
		fields = `coalesce(d.title,''),CASE WHEN d.head=t.head_sha AND d.reviewer=coalesce(b.reviewer_id,v.bot_id,0) THEN d.review ELSE '' END,
 coalesce(d.passed,0),coalesce(d.total,0),coalesce(d.failure,0),
 CASE WHEN d.head=t.head_sha AND d.ci='absent' AND t.ci_state!='absent' THEN 'empty'
      WHEN d.head=t.head_sha THEN d.ci ELSE t.ci_state END,
 CASE WHEN ?3 THEN (SELECT json_group_array(json_object('At',at,'Fact',fact) ORDER BY at,id) FROM task_events WHERE task_id=t.id) ELSE '[]' END`
	}
	freshness := "'',0,0,0"
	if version >= 17 {
		join += " LEFT JOIN revision_status e ON e.task_id=t.id"
		freshness = "coalesce(e.mergeability,''),coalesce(e.review_unknown,0),coalesce(e.ci_unknown,0),coalesce(e.merge_unknown,0)"
	}
	mergeState := "''"
	if version >= 25 {
		join += " LEFT JOIN merge_intents mi ON mi.task_id=t.id"
		mergeState = "CASE WHEN mi.state IN ('pending','queued') OR (mi.head=t.head_sha AND mi.target=t.target AND mi.pull_request=t.pull_request AND mi.branch=t.branch) THEN mi.state ELSE '' END"
	}
	if version >= 26 {
		join += " LEFT JOIN waiting_merges wm ON wm.task_id=t.id AND wm.version=t.version"
		mergeState = "CASE WHEN wm.task_id IS NOT NULL THEN 'waiting' ELSE " + mergeState + " END"
	}
	if version >= 27 {
		join += " LEFT JOIN merge_withdrawals mw ON mw.task_id=mi.task_id AND mw.version=mi.version"
		mergeState = "CASE WHEN mw.task_id IS NOT NULL AND mi.state IN ('pending','queued') THEN 'withdrawal unconfirmed' WHEN mw.task_id IS NOT NULL AND mi.state='merged' THEN 'already merged' WHEN mw.task_id IS NOT NULL AND mi.state='rejected' AND wm.task_id IS NULL THEN 'withdrawn' ELSE " + mergeState + " END"
	}
	detail := "''"
	if version >= 24 {
		detail = "CASE WHEN d.head=t.head_sha AND d.ci<>'' THEN d.ci_detail ELSE '' END"
	}
	fetch, fetchJoin := "'',0,0,0", ""
	if version >= 15 {
		// Retry previews can already have the separate deadline. For older
		// rows with only a combined wait, mirror migrateProviderDeadlines.
		separate := version >= 20
		if !separate {
			if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('fetch_failures') WHERE name='provider_until')").Scan(&separate); err != nil {
				return nil, err
			}
		}
		deadline := "coalesce(f.provider_until,0)"
		if !separate {
			deadline = "coalesce(f.due,0)*1000000"
		}
		fetchJoin = " LEFT JOIN fetch_failures f ON f.run_id=r.id"
		fetch = `coalesce(f.category,''),CASE WHEN f.version=t.version THEN f.due ELSE 0 END,coalesce(f.attempt,0),` + deadline
	}
	activity := "coalesce(r.started_at,0),0"
	if version >= 28 {
		activity = `coalesce(o.activity,r.started_at,0),coalesce(t.reason='interrupted' AND r.purpose IN ('repair','retry_repair','resume_repair') AND (r.turns>0 OR r.purpose='resume_repair') AND r.session_id<>'' AND r.baseline_sha=t.head_sha AND o.run_id IS NOT NULL AND NOT o.write_access AND NOT o.revoked AND EXISTS(SELECT 1 FROM run_recovery x WHERE x.run_id=r.id AND x.writer=r.writer AND x.exited),0)`
		fetchJoin += " LEFT JOIN run_owners o ON o.run_id=r.id AND o.writer=r.writer"
	}
	rows, err := db.QueryContext(ctx, `
 SELECT `+grantFields(version)+`,`+mergeState+`,`+freshness+`,`+activity+`,`+fetch+`,t.id,t.project_id,coalesce(r.ended_at,0),p.host,p.repository,b.project_id IS NOT NULL,t.issue,CASE WHEN r.purpose='sync' AND t.phase='Repairing' THEN 'Syncing' ELSE t.phase END,t.pull_request,
 `+fields+`,`+detail+`,t.repair_rounds,t.reason,t.paused,t.cancelled,
 `+recoveryFlags+`, coalesce(r.purpose IN ('retry_coding','retry_review','retry_fresh_review','retry_repair'),0),
 t.head_sha,t.target,CASE WHEN (r.status='running' OR r.status='blocked') AND r.reason!='authorization' THEN r.writer ELSE '' END,t.version,coalesce(r.baseline_sha,''),coalesce(r.id,0),coalesce(r.role,''),coalesce(r.agent,''),coalesce(r.status,''),coalesce(r.started_at,0),
 CASE WHEN ?3 THEN t.workspace ELSE '' END,
 CASE WHEN ?3 THEN coalesce((SELECT session_id FROM runs
 WHERE task_id=t.id AND role='Coder' AND session_id<>'' ORDER BY id DESC LIMIT 1),'') ELSE '' END,
 CASE WHEN ?3 THEN coalesce((SELECT session_id FROM runs
 WHERE task_id=t.id AND role='Reviewer' AND session_id<>'' ORDER BY id DESC LIMIT 1),'') ELSE '' END
 FROM tasks t JOIN projects p ON p.id=t.project_id
 LEFT JOIN gitlab_bots b ON b.project_id=p.id `+join+`
 LEFT JOIN runs r ON r.id=(SELECT max(id) FROM runs WHERE task_id=t.id) `+fetchJoin+`
 WHERE (?1=0 OR t.issue=?1) AND (?2 OR t.reason='termination_unconfirmed' OR (t.phase!='Done' AND t.cancelled=0))
 ORDER BY CASE WHEN r.status='running' THEN 0 ELSE 1 END,p.host,p.repository,t.issue`, issue, all || issue > 0, details)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tasks []TaskStatus
	for rows.Next() {
		var t TaskStatus
		var writer, events string
		if err := rows.Scan(&t.CanGrant, &t.GrantPending, &t.Grants, &t.GrantsUsed, &t.MergeState, &t.Mergeability, &t.ReviewUnknown, &t.CIUnknown, &t.MergeUnknown, &t.LastActivity, &t.ResumeRepair, &t.FetchCategory, &t.FetchDue, &t.FetchAttempt, &t.FetchProviderUntil, &t.ID, &t.ProjectID, &t.EndedAt, &t.Host, &t.Repository, &t.GitLab, &t.Issue, &t.Phase, &t.PullRequest,
			&t.Title, &t.Review, &t.Passed, &t.Total, &t.HasFailure, &t.CIState, &events, &t.CIDetail, &t.RepairRounds, &t.Reason, &t.Paused, &t.Cancelled,
			&t.RetryRepair, &t.ResumeSession, &t.RetryRun, &t.HeadSHA, &t.Target, &writer, &t.Version, &t.Revision, &t.RunID, &t.Role, &t.Agent, &t.Status, &t.StartedAt, &t.Workspace, &t.CoderSession, &t.ReviewerSession); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(events), &t.Events); err != nil {
			return nil, err
		}
		if writer != "" {
			t.Activity = activityID(writer, t.RunID)
		}
		t.Phase = DisplayPhase(t.Phase, t.Reason)
		if t.Phase == "Blocked" || t.Reason == "termination_unconfirmed" {
			if !safeReason(t.Reason) {
				t.Reason = "unknown"
			}
		} else if t.Phase != "Waiting" {
			t.Reason = ""
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// ActivityID distinguishes equal run numbers across different local databases
// and writer generations without publishing the random writer token.
func (t Task) ActivityID() string { return activityID(t.writer, t.RunID) }
func activityID(writer string, id int64) string {
	if writer == "" || id <= 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("activity/%s/%d", writer, id)))
	return fmt.Sprintf("%x", sum[:16])
}

// Dashboard contains one consistent local read, including finished tasks.
type Dashboard struct {
	Tasks    []TaskStatus
	Projects []ProjectStatus
	Runs     []RunStatus
}

// ProjectStatus shows the saved polling preference, independent of daemon availability.
type ProjectStatus struct {
	ID               int64
	Host, Repository string
	Enabled          bool
}

// RunStatus contains recorded progress, without tool output or writer metadata.
type RunStatus struct {
	ID, TaskID, Issue, StartedAt, EndedAt int64
	Host, Repository, Role, Agent, Status string
}

// ReadDashboard limits history to the newest 100 runs after issue selection.
func ReadDashboard(ctx context.Context, home string, issue int64) (Dashboard, error) {
	var d Dashboard
	err := readSnapshot(ctx, home, func(tx *sql.Tx, version int) error {
		var err error
		d.Tasks, err = taskStatuses(ctx, tx, version, true, issue, true)
		if err != nil {
			return err
		}
		// Before schema 9 no registrations could be enabled.
		query := "SELECT id,host,repository,0 FROM projects ORDER BY id"
		if version >= 9 {
			query = `SELECT p.id,p.host,p.repository,e.project_id IS NOT NULL FROM projects p
 LEFT JOIN enabled_projects e ON e.project_id=p.id ORDER BY p.id`
		}
		projects, err := tx.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer func() { _ = projects.Close() }()
		for projects.Next() {
			var p ProjectStatus
			if err := projects.Scan(&p.ID, &p.Host, &p.Repository, &p.Enabled); err != nil {
				return err
			}
			d.Projects = append(d.Projects, p)
		}
		if err := projects.Err(); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT r.id,r.task_id,p.host,p.repository,t.issue,r.role,r.agent,r.status,r.started_at,coalesce(r.ended_at,0)
 FROM runs r JOIN tasks t ON t.id=r.task_id JOIN projects p ON p.id=t.project_id
 WHERE ?1=0 OR t.issue=?1 ORDER BY r.id DESC LIMIT 100`, issue)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r RunStatus
			if err := rows.Scan(&r.ID, &r.TaskID, &r.Host, &r.Repository, &r.Issue, &r.Role, &r.Agent, &r.Status, &r.StartedAt, &r.EndedAt); err != nil {
				return err
			}
			d.Runs = append(d.Runs, r)
		}
		return rows.Err()
	})
	return d, err
}

// ReadCheckoutTask resolves one issue within a registered checkout in a single snapshot.
func ReadCheckoutTask(ctx context.Context, home, root string, issue int64) (TaskStatus, ProjectStatus, error) {
	var task TaskStatus
	var p ProjectStatus
	if issue <= 0 || !filepath.IsAbs(root) {
		return task, p, ErrNotFound
	}
	err := readSnapshot(ctx, home, func(tx *sql.Tx, version int) error {
		// The registered path is unique. Never fall back to another checkout.
		query := `SELECT id,host,repository,0 FROM projects WHERE path=?`
		if version >= 9 {
			query = `SELECT id,host,repository,EXISTS(SELECT 1 FROM enabled_projects WHERE project_id=projects.id) FROM projects WHERE path=?`
		}
		if err := tx.QueryRowContext(ctx, query, root).Scan(&p.ID, &p.Host, &p.Repository, &p.Enabled); err != nil {
			return err
		}
		tasks, err := taskStatuses(ctx, tx, version, true, issue, false)
		if err != nil {
			return err
		}
		for _, t := range tasks {
			if t.ProjectID == p.ID {
				if task.ID != 0 || t.ID <= 0 || t.Version <= 0 || p.ID <= 0 || t.Host != p.Host || t.Repository != p.Repository {
					return ErrStale
				}
				task = t
			}
		}
		return nil
	})
	if err == nil && task.ID == 0 {
		err = ErrNotFound
	}
	return task, p, err
}
