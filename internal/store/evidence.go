package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"

	"github.com/rivo/uniseg"
	"github.com/xiefenga/batonic/internal/platform"
)

// Keep the projection separate from task versions. Sequence breaks ties
// between observations and run boundaries within the same second.
const evidenceSchema = `
CREATE TABLE IF NOT EXISTS task_display (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
 title TEXT NOT NULL DEFAULT '', reviewer INTEGER NOT NULL DEFAULT 0,
 head TEXT NOT NULL DEFAULT '', review TEXT NOT NULL DEFAULT '',
 ci TEXT NOT NULL DEFAULT '', passed INTEGER NOT NULL DEFAULT 0,
 total INTEGER NOT NULL DEFAULT 0, failure INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE TABLE IF NOT EXISTS task_events (
 id INTEGER PRIMARY KEY, task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 at INTEGER NOT NULL DEFAULT (unixepoch()), fact TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS recent_events ON task_events(task_id,id);
CREATE TRIGGER IF NOT EXISTS trim_events AFTER INSERT ON task_events BEGIN
 DELETE FROM task_events WHERE task_id=new.task_id AND id <=
 (SELECT id FROM task_events WHERE task_id=new.task_id ORDER BY id DESC LIMIT 1 OFFSET 3);
END;
-- Seed upgraded tasks from at most two runs per task. Keep their original times.
WITH recent AS (
 SELECT r.id,r.task_id,r.started_at,r.ended_at,r.role FROM tasks t JOIN runs r ON r.id IN
 (SELECT id FROM runs WHERE task_id=t.id ORDER BY id DESC LIMIT 2)
 WHERE NOT EXISTS(SELECT 1 FROM task_events WHERE task_id=t.id)
)
INSERT INTO task_events(task_id,at,fact)
SELECT task_id,at,fact FROM (
 SELECT id,task_id,started_at AS at,role || ' started' AS fact,0 AS finished FROM recent
 UNION ALL
 SELECT id,task_id,ended_at,role || ' ended',1 FROM recent WHERE ended_at IS NOT NULL
) ORDER BY id,finished;
CREATE TRIGGER IF NOT EXISTS run_started AFTER INSERT ON runs BEGIN
 INSERT INTO task_events(task_id,at,fact) VALUES(new.task_id,new.started_at,new.role || ' started');
END;
CREATE TRIGGER IF NOT EXISTS run_ended AFTER UPDATE OF ended_at ON runs
 WHEN old.ended_at IS NULL AND new.ended_at IS NOT NULL BEGIN
 INSERT INTO task_events(task_id,at,fact) VALUES(new.task_id,new.ended_at,new.role || ' ended');
END;
CREATE TRIGGER IF NOT EXISTS task_progress AFTER UPDATE ON tasks BEGIN
 UPDATE task_display SET head='',review='',ci='',passed=0,total=0,failure=0
 WHERE task_id=new.id AND (old.head_sha<>new.head_sha OR old.pull_request<>new.pull_request);
 INSERT INTO task_events(task_id,fact) SELECT new.id,
 CASE WHEN new.gitlab THEN 'MR' ELSE 'PR' END || ' head verified'
 WHERE new.pull_request>0 AND (old.pull_request<>new.pull_request OR old.head_sha<>new.head_sha);
 INSERT INTO task_events(task_id,fact) SELECT new.id,new.phase
 WHERE new.phase IN ('Blocked','Repairing') AND old.phase<>new.phase;
END;
CREATE TRIGGER IF NOT EXISTS new_observation AFTER UPDATE ON task_display BEGIN
 INSERT INTO task_events(task_id,fact) SELECT new.task_id,'Review ' || new.review
 WHERE new.review<>'' AND (new.review<>old.review OR new.reviewer<>old.reviewer OR new.head<>old.head);
 INSERT INTO task_events(task_id,fact) SELECT new.task_id,'CI ' || CASE WHEN new.failure THEN 'failure pending' ELSE new.ci END
 WHERE new.ci<>'' AND (new.ci<>old.ci OR new.head<>old.head OR new.failure<>old.failure);
END;
PRAGMA user_version=13;`

// DisplayTitle bounds terminal text at a complete grapheme boundary.
func DisplayTitle(title string) string {
	title = strings.Map(func(r rune) rune {
		if r != '\u200d' && !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, title)
	title = strings.Join(strings.Fields(title), " ")
	g := uniseg.NewGraphemes(title)
	end := 0
	for g.Next() {
		_, n := g.Positions()
		if n > 1024 {
			break
		}
		end = n
	}
	return title[:end]
}

// SaveTitle refreshes only existing tasks. Missing data preserves offline titles.
func (s *Store) SaveTitle(ctx context.Context, project, issue int64, title string) error {
	title = DisplayTitle(title)
	if title == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO task_display(task_id,title)
 SELECT id,? FROM tasks WHERE project_id=? AND issue=?
 ON CONFLICT(task_id) DO UPDATE SET title=excluded.title WHERE title<>excluded.title`, title, project, issue)
	return err
}

const revisionSchema = `
CREATE TABLE IF NOT EXISTS revision_status (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
 tip TEXT NOT NULL, mergeability TEXT NOT NULL,
 review_unknown INTEGER NOT NULL, ci_unknown INTEGER NOT NULL, merge_unknown INTEGER NOT NULL
) STRICT;
CREATE TRIGGER IF NOT EXISTS reset_revision_status AFTER UPDATE ON tasks
 WHEN old.head_sha<>new.head_sha OR old.pull_request<>new.pull_request OR old.target<>new.target BEGIN
 DELETE FROM revision_status WHERE task_id=new.id;
 UPDATE task_display SET head='',review='',ci='',passed=0,total=0,failure=0 WHERE task_id=new.id;
END;
PRAGMA user_version=17;`

// ObserveStatus stores only authenticated, current-revision display facts.
// A nil CI skips checks. An incomplete read retains findings, never a positive gate.
func (s *Store) ObserveStatus(ctx context.Context, t Task, reviewer int64, r platform.Revision, ci *platform.CI) error {
	review := ""
	if r.HeadSHA == t.HeadSHA && t.HeadSHA != "" && reviewer == 0 {
		switch r.Verdict {
		case "LOCAL_PASS":
			review = "local pass"
		case "LOCAL_CHANGES":
			review = "local changes"
		case "":
			if r.ReviewObserved {
				review = "local pending"
			}
		}
	} else if r.HeadSHA == t.HeadSHA && t.HeadSHA != "" && reviewer > 0 {
		switch r.Verdict {
		case "APPROVED":
			review = "approved"
		case "CONFLICT":
			review = "conflict"
		case "DISMISSED":
			review = "dismissed"
		case "CHANGES_REQUESTED":
			review = "changes requested"
		case "":
			if r.ReviewObserved {
				review = "pending"
			}
		}
	} else if r.HeadSHA != "" && r.HeadSHA != t.HeadSHA {
		ci = &platform.CI{}
	}
	var checks platform.CI
	if ci != nil && ci.HeadSHA == t.HeadSHA {
		switch ci.State {
		case "disabled", "pending", "empty", "absent", "passed", "failed", "infrastructure":
			checks = *ci
			checks.Detail = DisplayTitle(ci.Detail)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// The immediate transaction serializes comparison and replacement. An
	// unchanged observation needs no writes, even after reopening the database.
	var old TaskStatus
	var tip string
	var actor int64
	err = tx.QueryRowContext(ctx, `SELECT coalesce(d.reviewer,0),coalesce(d.review,''),coalesce(d.ci,''),coalesce(d.ci_detail,''),
 coalesce(d.passed,0),coalesce(d.total,0),coalesce(d.failure,0),coalesce(e.tip,''),
 coalesce(e.mergeability,''),coalesce(e.review_unknown,0),coalesce(e.ci_unknown,0),coalesce(e.merge_unknown,0)
 FROM tasks t LEFT JOIN task_display d ON d.task_id=t.id LEFT JOIN revision_status e ON e.task_id=t.id
 WHERE t.id=? AND t.version=? AND t.project_id=? AND t.pull_request=? AND t.head_sha=? AND t.target=?`,
		t.ID, t.Version, t.ProjectID, t.PullRequest, t.HeadSHA, t.Target).Scan(&actor, &old.Review, &old.CIState, &old.CIDetail,
		&old.Passed, &old.Total, &old.HasFailure, &tip, &old.Mergeability, &old.ReviewUnknown, &old.CIUnknown, &old.MergeUnknown)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	previous, previousTip := old, tip
	stale := r.HeadSHA != "" && r.HeadSHA != t.HeadSHA
	if stale || r.TargetSHA != "" && tip != "" && tip != r.TargetSHA {
		old = TaskStatus{}
		tip = ""
	}
	if !stale && r.TargetSHA != "" {
		tip = r.TargetSHA
	}
	reviewUnknown := review == ""
	if reviewUnknown && actor == reviewer && old.Review != "approved" && old.Review != "local pass" {
		review = old.Review
	}
	ciUnknown := checks.State == ""
	if ci == nil {
		ciUnknown = old.CIUnknown
	}
	if ci == nil || ciUnknown && (old.HasFailure || old.CIState == "failed" || old.CIState == "infrastructure") {
		checks = platform.CI{State: old.CIState, Detail: old.CIDetail, Passed: old.Passed, Total: old.Total, HasFailure: old.HasFailure}
	}
	mergeUnknown := stale || r.HeadSHA == "" || r.MergeUnknown || r.Merged || r.Closed
	merge := "clear"
	if mergeUnknown {
		merge = ""
		if old.Mergeability == "conflict" {
			merge = old.Mergeability
		}
	} else if r.Conflict {
		merge = "conflict"
	}
	if previousTip == tip && actor == reviewer && previous.Mergeability == merge &&
		previous.ReviewUnknown == reviewUnknown && previous.CIUnknown == ciUnknown && previous.MergeUnknown == mergeUnknown &&
		previous.Review == review && previous.CIState == checks.State && previous.CIDetail == checks.Detail && previous.Passed == checks.Passed &&
		previous.Total == checks.Total && previous.HasFailure == checks.HasFailure {
		return nil
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO task_display(task_id) VALUES(?)`, t.ID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO revision_status VALUES(?,?,?,?,?,?)
 ON CONFLICT(task_id) DO UPDATE SET tip=excluded.tip,mergeability=excluded.mergeability,
 review_unknown=excluded.review_unknown,ci_unknown=excluded.ci_unknown,merge_unknown=excluded.merge_unknown`,
		t.ID, tip, merge, reviewUnknown, ciUnknown, mergeUnknown)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE task_display SET head=?,reviewer=?,review=?,ci=?,passed=?,total=?,failure=?,ci_detail=? WHERE task_id=?`,
		t.HeadSHA, reviewer, review, checks.State, checks.Passed, checks.Total, checks.HasFailure, checks.Detail, t.ID)
	if err != nil {
		return err
	}
	return tx.Commit()
}
