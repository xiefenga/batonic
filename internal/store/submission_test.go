package store

import (
	"errors"
	"strconv"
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
	secureMessageHome(t, home)
	if _, err := db.db.ExecContext(ctx, "INSERT INTO enabled_projects(project_id) VALUES(?)", task.ProjectID); err != nil {
		t.Fatal(err)
	}
	message := Instruction{"12345678901234567890123456789012", "check previous review"}
	if err := db.QueueMessage(ctx, task.Recipient(), message); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.StartSubmissionRetry(ctx, task, "focused", 24, 3, 10); !errors.Is(err, ErrStale) {
		t.Fatal("different actor", err)
	}
	retry, instruction, err := db.StartSubmissionRetry(ctx, task, "focused", 23, 3, 10)
	if err != nil || instruction != message || retry.Turns != 2 {
		t.Fatal("expected private context with exactly one retry", err)
	}
	if _, _, err := db.StartSubmissionRetry(ctx, task, "focused", 23, 3, 10); !errors.Is(err, ErrStale) {
		t.Fatal("duplicate dispatch", err)
	}
	seen, err := db.ReviewInputs(ctx, retry)
	if err != nil || !seen["focused"] {
		t.Fatal(seen, err)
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
	resumed, instruction, err = db.StartSubmissionRetry(ctx, resumed, "focused", 23, 4, 10)
	if err != nil || instruction != (Instruction{}) {
		t.Fatal("replayed instruction", err)
	}
	if _, _, err := db.StartSubmissionRetry(ctx, resumed, "focused", 23, 4, 10); !errors.Is(err, ErrStale) {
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
	if _, _, err := db.StartSubmissionRetry(ctx, task, "focused", 23, 2, 10); !errors.Is(err, ErrStale) {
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
		noMessages = "DROP TRIGGER expire_run_messages; DROP TRIGGER expire_task_messages; DROP TABLE task_messages;"
		noRequests = "DROP TRIGGER retire_request; DROP TABLE retry_requests;"
		inputs     = `DELETE FROM review_inputs;
 INSERT INTO review_inputs SELECT id,'saved' FROM runs WHERE purpose='review';`
	)
	for _, tc := range []struct {
		name                                                 string
		version                                              int
		revision, messages, requests, input, ledger, pending bool
	}{
		{name: "revision", version: 17, revision: true},
		{name: "pending", version: 17, ledger: true, pending: true},
		{name: "discussion-only", version: 17, pending: true},
		{name: "submission", version: 17, ledger: true},
		{name: "input", version: 17, input: true},
		{name: "revision-input", version: 18, revision: true, input: true},
		{name: "revision-pending", version: 18, revision: true, pending: true},
		{name: "combined", version: 18, revision: true, input: true, ledger: true},
		{name: "message-input", version: 19, revision: true, messages: true, input: true},
		{name: "requests", version: 20, revision: true, messages: true, requests: true},
		{name: "inputs-and-submissions-only", version: 21, revision: true, messages: true, requests: true, input: true, ledger: true},
		{name: "sync-and-review", version: 22, revision: true, messages: true, requests: true, input: true},
		{name: "sync-and-ledger", version: 22, revision: true, messages: true, requests: true, input: true, ledger: true, pending: true},
		{name: "sync-missing-discussion", version: 23, revision: true, messages: true, requests: true, input: true, ledger: true},
		{name: "requests-input", version: 21, revision: true, messages: true, requests: true, input: true},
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
				var err error
				task, _, err = db.StartSubmissionRetry(ctx, task, "focused", 23, 2, 10)
				if err != nil {
					t.Fatal(err)
				}
			}
			layout := "DROP TRIGGER sync_progress; DROP TABLE target_syncs;"
			if tc.version >= 22 {
				layout = "INSERT INTO target_syncs SELECT id,task_id,'source','target',1 FROM runs WHERE role='Coder';"
			}
			if !tc.revision {
				layout += noRevision
			}
			if !tc.messages {
				layout += noMessages
			} else {
				if _, err := db.db.ExecContext(ctx, `INSERT INTO task_messages(id,run_id,version,binding,state) VALUES('saved',?,?, 'binding','delivered')`, task.RunID, task.Version); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.requests {
				layout += noRequests
			} else {
				if _, err := db.db.ExecContext(ctx, "INSERT INTO retry_requests VALUES(?,?,'review',2)", task.ID, task.Version); err != nil {
					t.Fatal(err)
				}
			}
			if tc.input {
				layout += inputs
			} else {
				layout += "DROP TABLE review_inputs;"
			}
			if tc.pending {
				if err := db.BeginDiscussion(ctx, task); err != nil {
					t.Fatal(err)
				}
			} else {
				layout += "DROP TABLE pending_gitlab_discussions;"
			}
			if !tc.ledger && !tc.pending {
				layout += "DROP TABLE review_submissions;"
			}
			layout += "PRAGMA user_version=" + strconv.Itoa(tc.version)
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
				if err != nil || sub.Discussion != tc.pending || sub.Attempted != (tc.ledger || tc.pending) || tc.ledger && sub.Retries != 1 {
					t.Fatal(sub, err)
				}
				var schema, count int
				if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schema); err != nil || schema != currentSchemaVersion {
					t.Fatal(schema, err)
				}
				if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('revision_status','task_messages','retry_requests','review_submissions','pending_gitlab_discussions')").Scan(&count); err != nil || count != 5 {
					t.Fatal(count, err)
				}
				if tc.version >= 22 {
					if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM target_syncs WHERE task_id=? AND combined=1 AND target='target'", task.ID).Scan(&count); err != nil || count != 1 {
						t.Fatal(count, err)
					}
				}
				if tc.messages {
					if state, err := MessageState(ctx, home, "saved"); err != nil || state != "delivered" {
						t.Fatal(state, err)
					}
				}
				if tc.requests {
					var budget int
					if err := db.db.QueryRowContext(ctx, "SELECT budget FROM retry_requests WHERE task_id=?", task.ID).Scan(&budget); err != nil || budget != 2 {
						t.Fatal(budget, err)
					}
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
