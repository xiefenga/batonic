package store

import (
	"context"
	"database/sql"
	"errors"
)

// RecordLocalReview fences a receipt to the active Reviewer reservation.
func (s *Store) RecordLocalReview(ctx context.Context, t Task, verdict, findings string) error {
	res, err := s.db.ExecContext(ctx, `INSERT INTO local_reviews
 SELECT r.id,t.head_sha,?,? FROM runs r JOIN tasks t ON t.id=r.task_id JOIN project_identity i ON i.project_id=t.project_id
 WHERE i.mode IN ('personal','single-bot') AND t.id=? AND t.version=? AND t.head_sha=? AND t.pull_request=? AND t.phase='RunningReview'
 AND t.paused=0 AND t.cancelled=0 AND r.id=? AND r.writer=? AND r.role='Reviewer' AND r.status='running'
 AND r.session_id=? AND r.session_id<>'' AND r.turns=? AND r.turns>0 AND r.baseline_sha=t.head_sha AND r.pull_request=t.pull_request`,
		verdict, findings, t.ID, t.Version, t.HeadSHA, t.PullRequest, t.RunID, s.writer, t.SessionID, t.Turns)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return ErrStale
	}
	return nil
}

// LocalReview returns only the latest review of this exact task revision.
func (s *Store) LocalReview(ctx context.Context, t Task) (string, string, error) {
	var verdict, findings string
	err := s.db.QueryRowContext(ctx, `SELECT l.verdict,l.findings FROM local_reviews l JOIN runs r ON r.id=l.run_id
 JOIN tasks t ON t.id=r.task_id JOIN project_identity i ON i.project_id=t.project_id
 WHERE i.mode IN ('personal','single-bot') AND t.id=? AND t.head_sha=? AND l.head=t.head_sha AND t.pull_request=?
 AND r.pull_request=t.pull_request AND r.baseline_sha=l.head AND r.role='Reviewer'
 AND (r.status='verified' OR r.id=? AND (r.status='running' OR EXISTS(SELECT 1 FROM run_recovery WHERE run_id=r.id AND observed=1)))
 AND NOT EXISTS(SELECT 1 FROM runs n WHERE n.task_id=t.id AND n.id>r.id AND n.role='Reviewer')`, t.ID, t.HeadSHA, t.PullRequest, t.RunID).Scan(&verdict, &findings)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return verdict, findings, err
}

// LocalReviewBase returns the last verified sync target for this change.
// A pending combined sync still repairs findings on the pre-sync head.
func (s *Store) LocalReviewBase(ctx context.Context, t Task) (string, error) {
	var base string
	err := s.db.QueryRowContext(ctx, `SELECT sy.target FROM target_syncs sy
 JOIN runs r ON r.id=sy.run_id AND r.task_id=sy.task_id
 WHERE sy.task_id=? AND r.pull_request=? AND r.purpose='sync' AND r.status='verified'
 ORDER BY r.id DESC LIMIT 1`, t.ID, t.PullRequest).Scan(&base)
	if errors.Is(err, sql.ErrNoRows) {
		return t.BaselineSHA, nil
	}
	return base, err
}
