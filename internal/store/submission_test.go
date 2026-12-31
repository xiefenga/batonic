package store

import (
	"errors"
	"testing"
)

func TestSubmissionReservation(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := trackedPR(t, db)
	task = ok(db.BeginRun(ctx, task, "review", "codex", t.TempDir()))
	task = ok(db.SaveSession(ctx, task, "review-A", nil))
	task = ok(db.StartTurn(ctx, task))
	if err := db.RecordSubmission(ctx, task, 23, false); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordSubmission(ctx, task, 23, false); !errors.Is(err, ErrStale) {
		t.Fatal("duplicate attempt", err)
	}
	if _, err := db.StartTurn(ctx, task); !errors.Is(err, ErrStale) {
		t.Fatal("ordinary turn bypassed submission guard", err)
	}
	if _, err := db.StartSubmissionRetry(ctx, task, 24, 3, 10); !errors.Is(err, ErrStale) {
		t.Fatal("different actor", err)
	}
	retry := ok(db.StartSubmissionRetry(ctx, task, 23, 3, 10))
	if _, err := db.StartSubmissionRetry(ctx, task, 23, 3, 10); !errors.Is(err, ErrStale) {
		t.Fatal("duplicate dispatch", err)
	}
	if err := db.RecordSubmission(ctx, task, 23, true); !errors.Is(err, ErrStale) {
		t.Fatal("late release", err)
	}
	if err := db.ConfirmExit(ctx, retry); err != nil {
		t.Fatal(err)
	}
	blocked := ok(db.EndRun(ctx, retry, "", "interrupted"))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	resumed := ok(db.ResumeReview(ctx, blocked))
	resumed = ok(db.SaveSession(ctx, resumed, "review-A", nil))
	resumed = ok(db.StartSubmissionRetry(ctx, resumed, 23, 4, 10))
	if _, err := db.StartSubmissionRetry(ctx, resumed, 23, 4, 10); !errors.Is(err, ErrStale) {
		t.Fatal("restart reset budget", err)
	}
	sub, err := db.ReviewSubmission(ctx, resumed, 23)
	if err != nil || sub.Retries != 2 || sub.Turns != 3 || resumed.RunID == retry.RunID || resumed.RepairRounds != 0 {
		t.Fatal(sub, resumed, err)
	}
}

func TestDiscussionFence(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := trackedPR(t, db)
	task = ok(db.BeginRun(ctx, task, "review", "codex", t.TempDir()))
	task = ok(db.SaveSession(ctx, task, "review-A", nil))
	task = ok(db.StartTurn(ctx, task))
	if err := db.BeginDiscussion(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := db.BeginDiscussion(ctx, task); !errors.Is(err, ErrStale) {
		t.Fatal("duplicate note", err)
	}
	if err := db.RecordSubmission(ctx, task, 23, false); !errors.Is(err, ErrStale) {
		t.Fatal("approval raced pending note", err)
	}
	if err := db.ConfirmOptionalDiscussion(ctx, task); err != nil {
		t.Fatal(err)
	}
	sub, err := db.ReviewSubmission(ctx, task, 23)
	if err != nil || sub.Attempted || sub.Possible || sub.Retries != 0 {
		t.Fatal(sub, err)
	}
	if err := db.BeginDiscussion(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartSubmissionRetry(ctx, task, 23, 2, 10); !errors.Is(err, ErrStale) {
		t.Fatal("retried pending note", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	sub, err = db.ReviewSubmission(ctx, task, 23)
	if err != nil || !sub.Discussion || !sub.Attempted || !sub.Possible || sub.Retries != 0 {
		t.Fatal(sub, err)
	}
}

func TestSubmissionPreviewUpgrade(t *testing.T) {
	const (
		noRevision = "DROP TRIGGER reset_revision_status; DROP TABLE revision_status;"
		noLedger   = "DROP TABLE review_submissions;"
		inputs     = `CREATE TABLE review_inputs (run_id INTEGER NOT NULL REFERENCES runs(id), digest TEXT NOT NULL, PRIMARY KEY(run_id,digest)) STRICT;
 INSERT INTO review_inputs SELECT id,'saved' FROM runs WHERE purpose='review';`
	)
	for _, tc := range []struct {
		name, layout  string
		ledger, input bool
	}{
		{"revision", noLedger + "PRAGMA user_version=17", false, false},
		{"pending", noRevision + "PRAGMA user_version=17", true, false},
		{"submission", noRevision + "PRAGMA user_version=17", true, false},
		{"input", noRevision + noLedger + inputs + "PRAGMA user_version=17", false, true},
		{"revision-input", noLedger + inputs + "PRAGMA user_version=18", false, true},
		{"combined", inputs + "PRAGMA user_version=18", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
			db := openStore(t, home)
			task := trackedPR(t, db)
			task = ok(db.BeginRun(ctx, task, "review", "codex", t.TempDir()))
			task = ok(db.SaveSession(ctx, task, "review-A", nil))
			task = ok(db.StartTurn(ctx, task))
			if tc.ledger {
				if err := db.RecordSubmission(ctx, task, 23, false); err != nil {
					t.Fatal(err)
				}
				task = ok(db.StartSubmissionRetry(ctx, task, 23, 2, 10))
			}
			pending := tc.name == "pending"
			layout := tc.layout
			if pending {
				if err := db.BeginDiscussion(ctx, task); err != nil {
					t.Fatal(err)
				}
			} else {
				layout = "DROP TABLE pending_gitlab_discussions;" + layout
			}
			if _, err := db.db.ExecContext(ctx, layout); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				rows, err := ReadStatus(ctx, home, true, task.Issue)
				if err != nil || len(rows) != 1 || rows[0].Version != task.Version {
					t.Fatal(rows, err)
				}
				d, err := ReadDashboard(ctx, home, task.Issue)
				if err != nil || len(d.Tasks) != 1 || d.Tasks[0].ID != task.ID {
					t.Fatal(d, err)
				}
				db = openStore(t, home)
				sub, err := db.ReviewSubmission(ctx, task, 23)
				if err != nil || sub.Discussion != pending || sub.Attempted != tc.ledger || tc.ledger && sub.Retries != 1 {
					t.Fatal(sub, err)
				}
				if tc.input {
					var digest string
					if err := db.db.QueryRowContext(ctx, "SELECT digest FROM review_inputs WHERE run_id=?", task.RunID).Scan(&digest); err != nil || digest != "saved" {
						t.Fatal(digest, err)
					}
				}
			}
		})
	}
}
