package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"strings"
)

// Existing runs have no exit certificate. Never infer one from elapsed time,
// a missing PID, the end of an ACP turn or reopening the database.
const recoverySchema = `CREATE TABLE IF NOT EXISTS run_recovery (
 run_id INTEGER PRIMARY KEY REFERENCES runs(id),
 writer TEXT NOT NULL,
 exited INTEGER NOT NULL DEFAULT 0 CHECK(exited IN (0,1)),
 observed INTEGER NOT NULL DEFAULT 0 CHECK(observed IN (0,1)),
 verdict TEXT NOT NULL DEFAULT ''
) STRICT;
PRAGMA user_version=10;`

// ConfirmExit records the owning supervisor's successful process-tree reap
// before the separate transaction that finishes the run.
func (s *Store) ConfirmExit(ctx context.Context, t Task) error {
	return s.confirmExit(ctx, t, "")
}

// ConfirmStartupExit records the eligible pre-prompt stage atomically with
// the supervisor certificate. A zero turn count alone cannot imply a stage.
func (s *Store) ConfirmStartupExit(ctx context.Context, t Task, stage string) error {
	if !StartupFailure(stage) || stage == StartupFetch || t.SessionID != "" || t.Turns != 0 {
		return ErrStale
	}
	return s.confirmExit(ctx, t, stage)
}

func (s *Store) confirmExit(ctx context.Context, t Task, stage string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO run_recovery(run_id,writer,exited)
 SELECT r.id,r.writer,1 FROM runs r JOIN tasks t ON t.id=r.task_id
 WHERE r.id=? AND t.id=? AND r.writer=? AND r.status='running' AND r.ended_at IS NULL
 AND (t.version=? OR ((t.paused OR t.cancelled) AND t.reason='termination_unconfirmed'))
 ON CONFLICT DO NOTHING RETURNING run_id`, t.RunID, t.ID, s.writer, t.Version).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrStale
	}
	if err != nil {
		return err
	}
	if stage != "" {
		err = tx.QueryRowContext(ctx, `UPDATE runs SET reason=? WHERE id=? AND reason='' AND turns=0 AND session_id='' RETURNING id`, stage, id).Scan(&id)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Recovery identifies the original reservation, including on repeated polls.
type Recovery struct {
	Role, Purpose, Baseline, Verdict string
	PullRequest                      int64
	Exited, Observed, Uncertain      bool
	neverLaunched                    bool
}

// IsRepair identifies both original and explicitly retried repair runs.
func (r Recovery) IsRepair() bool {
	return r.Purpose == "repair" || r.Purpose == "retry_repair" || r.Purpose == "resume_repair"
}

// UpdatesBranch includes syncs for push reconciliation only. A sync
// reservation must never qualify for a startup repair retry.
func (r Recovery) UpdatesBranch() bool {
	return r.IsRepair() || r.Purpose == "sync"
}

// Recovery reads the process proof bound to this exact run and writer.
func (s *Store) Recovery(ctx context.Context, t Task) (Recovery, error) {
	return readRecovery(ctx, s.db, t)
}

// Keep poll discovery and run inspection in sync. An interrupted prompt
// can have completed a remote write before the execution deadline.
const uncertainRun = `r.status='blocked' AND r.turns>0 AND coalesce(x.exited,0)
 AND (r.reason IN ('review_submission_limit','review_submission_uncertain','agent','uncertain','ambiguous','repair_unverified','interrupted')
 OR (r.pull_request=0 AND r.reason IN ('retry_exhausted','rate_limit')))`

func readRecovery(ctx context.Context, db reader, t Task) (Recovery, error) {
	var r Recovery
	err := db.QueryRowContext(ctx, `SELECT r.role,r.purpose,r.baseline_sha,r.pull_request,
 coalesce(x.exited,0),r.status='blocked' AND coalesce(x.observed,0),coalesce(x.verdict,''),
 `+uncertainRun+`,
 r.purpose='unstarted_repair' AND r.role='Coder' AND r.status='blocked' AND r.reason='not_launched'
 AND r.ended_at IS NOT NULL AND r.turns=0 AND r.session_id='' AND r.head_sha=r.baseline_sha
 FROM runs r LEFT JOIN run_recovery x ON x.run_id=r.id AND x.writer=r.writer
 WHERE r.id=? AND r.task_id=? AND r.writer=?`, t.RunID, t.ID, t.writer).Scan(&r.Role, &r.Purpose, &r.Baseline, &r.PullRequest, &r.Exited, &r.Observed, &r.Verdict, &r.Uncertain, &r.neverLaunched)
	return r, err
}

// Observation contains independently checked remote facts for a lost run.
type Observation struct {
	CIDetail string
	Outcome
	CI, Verdict, IssueState string
	Passed, Total           int
	HasFailure              bool
	Merged                  bool
}

var errUnchanged = errors.New("unchanged recovery observation")

// Reconcile seals an orphan without transferring writer ownership. Persist
// the remote revision, CI clock, run and next action in the same transaction.
func (s *Store) Reconcile(ctx context.Context, t Task, r Recovery, o Observation) (Task, error) {
	switch o.Verdict {
	case "", "LOCAL_PASS", "LOCAL_CHANGES", "APPROVED", "CHANGES_REQUESTED", "DISMISSED", "CONFLICT":
	default:
		return Task{}, ErrStale
	}
	o.IssueState = strings.ToLower(o.IssueState)
	if o.Reason != "" && !safeReason(o.Reason) || o.Branch != "" && !branchName(o.Branch) ||
		o.HeadSHA != "" && !fullSHA(o.HeadSHA) || o.IssueState != "" && o.IssueState != "open" && o.IssueState != "closed" && o.IssueState != "unknown" {
		return Task{}, ErrStale
	}
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Paused || c.Pending || !c.running() && c.Phase != "Blocked" || c.writer != t.writer ||
			c.SessionID != t.SessionID || c.Agent != t.Agent || c.RunWorkspace != t.RunWorkspace || !maps.Equal(c.Options, t.Options) {
			return ErrStale
		}
		current, err := readRecovery(ctx, tx, *c)
		if err != nil {
			return err
		}
		if current != r || c.Phase == "Blocked" && !r.Observed && !r.Uncertain && c.Reason != "termination_unconfirmed" {
			return ErrStale
		}
		if o.HeadSHA != "" && o.HeadSHA != c.HeadSHA {
			if r.Role != "Coder" || c.Turns == 0 || c.SessionID == "" ||
				c.PullRequest > 0 && (!r.UpdatesBranch() || r.Baseline != c.HeadSHA) ||
				o.Branch == "" || o.Branch == c.Target || c.Branch != "" && c.Branch != o.Branch {
				return ErrStale
			}
			var replay bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE task_id=? AND baseline_sha=? COLLATE NOCASE)`, c.ID, o.HeadSHA).Scan(&replay); err != nil {
				return err
			}
			if replay {
				return ErrStale
			}
			c.HeadSHA, c.Branch = o.HeadSHA, o.Branch
			c.CIStarted, c.CIState, c.Reviewed = 0, "", false
		}
		if o.PullRequest > 0 {
			if c.PullRequest != 0 && c.PullRequest != o.PullRequest || c.HeadSHA != o.HeadSHA || c.Branch != o.Branch {
				return ErrStale
			}
			c.PullRequest = o.PullRequest
		}
		if o.IssueState != "" {
			c.IssueState = o.IssueState
		}
		if o.CI != "" {
			if err := c.observeCI(o.CI); err != nil {
				return err
			}
			// A rerun can supersede the display even when the head and aggregate
			// state are unchanged. A new head resets the projection in task_progress.
			if c.HeadSHA == t.HeadSHA && c.HeadSHA != "" {
				if _, err := tx.ExecContext(ctx, `UPDATE revision_status SET ci_unknown=0 WHERE task_id=? AND ci_unknown=1`, c.ID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO task_display(task_id) VALUES(?)`, c.ID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE task_display SET head=?1,ci=?2,passed=?3,total=?4,failure=?5,ci_detail=?7
 WHERE task_id=?6 AND (head<>?1 OR ci<>?2 OR passed<>?3 OR total<>?4 OR failure<>?5 OR ci_detail<>?7)`,
					c.HeadSHA, c.CIState, o.Passed, o.Total, o.HasFailure, c.ID, DisplayTitle(o.CIDetail)); err != nil {
					return err
				}
			}
		}
		c.Phase, c.Reason = "Blocked", o.Reason
		status := "blocked"
		if c.Revoked {
			c.Reason = "authorization"
		}
		if !r.Exited {
			c.Reason = "termination_unconfirmed"
		}
		if o.Merged && c.PullRequest > 0 {
			c.Phase, c.Reason = "Done", ""
		} else if c.Reason == "" {
			if c.PullRequest <= 0 || c.SessionID == "" || c.Turns == 0 ||
				r.Role == "Reviewer" && o.Verdict != "APPROVED" && o.Verdict != "CHANGES_REQUESTED" && o.Verdict != "LOCAL_PASS" && o.Verdict != "LOCAL_CHANGES" ||
				r.UpdatesBranch() && c.HeadSHA == r.Baseline {
				return ErrStale
			}
			c.Phase, status = "Reviewing", "verified"
		}
		if r.Observed && c.Phase == t.Phase && c.Reason == t.Reason &&
			c.HeadSHA == t.HeadSHA && c.PullRequest == t.PullRequest && c.CIState == t.CIState &&
			c.IssueState == t.IssueState && r.Verdict == o.Verdict {
			return errUnchanged
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_recovery(run_id,writer,observed,verdict) VALUES(?,?,1,?)
 ON CONFLICT(run_id) DO UPDATE SET observed=1,verdict=excluded.verdict`, c.RunID, c.writer, o.Verdict); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE runs SET status=?,reason=?,head_sha=?,pull_request=?,ended_at=coalesce(ended_at,unixepoch()) WHERE id=?`, status, c.Reason, c.HeadSHA, c.PullRequest, c.RunID)
		return err
	})
}

// A crash can separate ConfirmExit from FinishStopped. Only the latest
// controlled run with its own writer's exit certificate can be sealed.
func recoverControlled(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, taskQuery+`
 JOIN run_recovery x ON x.run_id=r.id AND x.writer=r.writer
 WHERE (t.paused OR t.cancelled) AND t.reason='termination_unconfirmed'
 AND t.phase IN ('Coding','RunningReview','Repairing')
 AND r.status='running' AND r.ended_at IS NULL
 AND x.exited=1 AND x.observed=0`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var tasks []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return err
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, t := range tasks {
		proof, err := readRecovery(ctx, tx, t)
		if err != nil {
			return err
		}
		var reason string
		if err := tx.QueryRowContext(ctx, "SELECT reason FROM runs WHERE id=?", t.RunID).Scan(&reason); err != nil {
			return err
		}
		if reason == "" {
			reason = "interrupted"
		} else if !t.Revoked && (!StartupFailure(reason) || reason == StartupFetch || t.Turns != 0 || t.SessionID != "") {
			continue
		}
		// A crash can also occur between ConfirmExit and FinishStopped.
		// Exit proves the process stopped, not that its write settled.
		res, err := tx.ExecContext(ctx, "UPDATE run_owners SET orphan=1 WHERE run_id=? AND writer=? AND write_access", t.RunID, t.writer)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
			reason = "uncertain"
		}
		if _, err = sealControlled(ctx, tx, t, proof, reason, false); err != nil {
			return err
		}
	}
	return nil
}
