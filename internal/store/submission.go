package store

import (
	"context"
	"database/sql"
	"errors"
)

const submissionSchema = `
CREATE TABLE IF NOT EXISTS review_submissions (
 run_id INTEGER PRIMARY KEY REFERENCES runs(id),
 reviewer INTEGER NOT NULL CHECK(reviewer>0),
 attempt_turn INTEGER NOT NULL DEFAULT 0 CHECK(attempt_turn>=0),
 withdrawn INTEGER NOT NULL DEFAULT 0 CHECK(withdrawn IN (0,1)),
 possible INTEGER NOT NULL CHECK(possible IN (0,1)),
 retries INTEGER NOT NULL DEFAULT 0 CHECK(retries BETWEEN 0 AND 2)
) STRICT;
PRAGMA user_version=18;`

// Submission records managed transport evidence, never model output.
type Submission struct {
	Attempted, Possible bool
	Retries, Turns      int
}

// ReviewSubmission includes previous runs on the revision so an interrupted
// continuation cannot reset the budget or forget an uncertain write.
func (s *Store) ReviewSubmission(ctx context.Context, t Task, reviewer int64) (Submission, error) {
	return reviewSubmission(ctx, s.db, t, reviewer)
}

func reviewSubmission(ctx context.Context, db reader, t Task, reviewer int64) (Submission, error) {
	var v Submission
	var changed bool
	err := db.QueryRowContext(ctx, `SELECT coalesce(max(s.withdrawn=0),0),coalesce(max(s.possible AND NOT s.withdrawn),0),
 coalesce(sum(s.retries),0),coalesce(sum(r.turns),0),
 coalesce(max(NOT s.withdrawn AND (s.reviewer<>? OR r.session_id<>? OR r.agent<>? OR r.workspace<>?)),0)
 FROM runs r LEFT JOIN review_submissions s ON s.run_id=r.id
 WHERE r.task_id=? AND r.role='Reviewer' AND r.baseline_sha=? AND r.pull_request=?`,
		reviewer, t.SessionID, t.Agent, t.RunWorkspace, t.ID, t.HeadSHA, t.PullRequest).Scan(&v.Attempted, &v.Possible, &v.Retries, &v.Turns, &changed)
	if changed && v.Attempted {
		return v, ErrStale
	}
	return v, err
}

// RecordSubmission fences credential release or proxy forwarding. A later
// rejected request cannot clear a possible write. Only one release is safe.
func (s *Store) RecordSubmission(ctx context.Context, t Task, reviewer int64, possible bool) error {
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO review_submissions(run_id,reviewer,possible,attempt_turn)
 SELECT r.id,?,?,r.turns FROM runs r JOIN tasks t ON t.id=r.task_id
 WHERE r.id=? AND t.id=? AND t.version=? AND t.head_sha=? AND r.baseline_sha=t.head_sha
 AND r.writer=? AND r.role='Reviewer' AND r.status='running' AND r.reason='' AND r.turns=? AND r.turns>0
 AND t.phase='RunningReview' AND NOT t.paused AND NOT t.cancelled
 ON CONFLICT(run_id) DO UPDATE SET possible=excluded.possible,attempt_turn=excluded.attempt_turn
 WHERE reviewer=excluded.reviewer AND possible=0 AND
 ((excluded.possible AND attempt_turn=excluded.attempt_turn) OR
 (NOT excluded.possible AND attempt_turn<excluded.attempt_turn)) RETURNING run_id`,
		reviewer, possible, t.RunID, t.ID, t.Version, t.HeadSHA, s.writer, t.Turns).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrStale
	}
	return err
}

// StartSubmissionRetry charges a focused continuation in the same transaction
// as its prompt. The caller has reconciled two complete native snapshots.
func (s *Store) StartSubmissionRetry(ctx context.Context, t Task, reviewer int64, maxRetries, maxTurns int) (Task, error) {
	return s.startTurn(ctx, t, func(tx *sql.Tx, c Task) error {
		if c.Phase != "RunningReview" || c.Paused {
			return ErrStale
		}
		v, err := reviewSubmission(ctx, tx, c, reviewer)
		if err != nil {
			return err
		}
		if !v.Attempted || v.Possible || v.Retries >= min(2, maxRetries) || v.Turns >= maxTurns {
			return ErrStale
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO review_submissions(run_id,reviewer,possible,retries) VALUES(?,?,0,1)
 ON CONFLICT(run_id) DO UPDATE SET retries=retries+1`, c.RunID, reviewer)
		return err
	})
}

// ConfirmWithdrawal settles previous attempts only after explicit fresh
// GitLab recovery has removed and verified the retained bot approval.
func (s *Store) ConfirmWithdrawal(ctx context.Context, t Task, reviewer int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE review_submissions SET withdrawn=1 WHERE reviewer=? AND run_id IN
 (SELECT old.id FROM runs old JOIN runs active ON active.task_id=old.task_id AND old.baseline_sha=active.baseline_sha AND old.pull_request=active.pull_request
 WHERE active.id=? AND active.task_id=? AND active.writer=? AND active.purpose='fresh_review' AND active.status='running' AND active.turns=0 AND old.id<active.id)`, reviewer, t.RunID, t.ID, s.writer)
	return err
}
