package store

import (
	"context"
	"database/sql"
	"strings"

	"github.com/xiefenga/batonic/internal/platform"
)

// ReviewHistory is the union of inputs already presented on this revision.
type ReviewHistory map[string]bool

// New reports whether at least one input has never been presented.
func (h ReviewHistory) New(inputs platform.ReviewInputs) bool {
	for _, key := range strings.Fields(string(inputs)) {
		if !h[key] {
			return true
		}
	}
	return false
}

// ReviewInputs loads consumed fingerprints across all sessions on the head.
func (s *Store) ReviewInputs(ctx context.Context, t Task) (ReviewHistory, error) {
	return reviewInputs(ctx, s.db, t)
}

func reviewInputs(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, t Task) (ReviewHistory, error) {
	rows, err := db.QueryContext(ctx, `SELECT i.digest FROM review_inputs i JOIN runs r ON r.id=i.run_id
 WHERE r.task_id=? AND r.pull_request=? AND r.baseline_sha=? AND r.role='Reviewer'`, t.ID, t.PullRequest, t.HeadSHA)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	h := ReviewHistory{}
	for rows.Next() {
		var digest string
		if err := rows.Scan(&digest); err != nil {
			return nil, err
		}
		h[digest] = true
	}
	return h, rows.Err()
}

func saveReviewInputs(ctx context.Context, tx *sql.Tx, t Task, inputs platform.ReviewInputs) error {
	// An empty marker distinguishes an observed empty conversation from a legacy run.
	for _, key := range append(strings.Fields(string(inputs)), "") {
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_inputs VALUES(?,?) ON CONFLICT DO NOTHING`, t.RunID, key); err != nil {
			return err
		}
	}
	return nil
}

func missingReview(ctx context.Context, tx *sql.Tx, t Task) error {
	if t.Paused || t.Phase != "Blocked" || t.Reason != "review_missing" || !t.Reviewed || t.SessionID == "" || t.PullRequest <= 0 || !fullSHA(t.HeadSHA) {
		return ErrStale
	}
	var ok bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs r JOIN run_recovery x ON x.run_id=r.id AND x.writer=r.writer
 WHERE r.id=? AND r.task_id=? AND r.role='Reviewer' AND r.status='blocked' AND r.reason='review_missing'
 AND r.ended_at IS NOT NULL AND r.turns>0 AND r.baseline_sha=? AND r.head_sha=r.baseline_sha
 AND r.pull_request=? AND x.exited=1 AND x.observed=0)`, t.RunID, t.ID, t.HeadSHA, t.PullRequest).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrStale
	}
	return nil
}

// Preview databases can retain an unconfirmed remote write. Guard only
// new prompts so a late native verdict can still complete the original run.
func checkReviewSubmission(ctx context.Context, tx *sql.Tx, runID int64) error {
	// A pending GitLab discussion can precede the submission record.
	for _, check := range []struct{ table, query string }{
		{"review_submissions", `SELECT EXISTS(SELECT 1 FROM review_submissions WHERE run_id=? AND possible=1)`},
		{"pending_gitlab_discussions", `SELECT EXISTS(SELECT 1 FROM pending_gitlab_discussions WHERE run_id=?)`},
	} {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)`, check.table).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			continue
		}
		var pending bool
		if err := tx.QueryRowContext(ctx, check.query, runID).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return ErrStale
		}
	}
	return nil
}

// ContinueMissingReview reserves one continuation, or establishes a legacy baseline.
func (s *Store) ContinueMissingReview(ctx context.Context, t Task, inputs platform.ReviewInputs) (Task, error) {
	return s.beginRun(ctx, t, "review", t.Agent, t.RunWorkspace, "review_missing", &inputs)
}

// AcceptLateReview returns a completed review to ordinary gate evaluation.
func (s *Store) AcceptLateReview(ctx context.Context, t Task) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, current *Task) error {
		if err := missingReview(ctx, tx, *current); err != nil {
			return err
		}
		current.Phase, current.Reason = "Reviewing", ""
		return nil
	})
}
