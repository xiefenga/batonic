package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

const dropRetryPreview = `DROP TRIGGER retire_request; DROP TABLE retry_requests;
 ALTER TABLE read_retries DROP COLUMN provider_until;
 ALTER TABLE fetch_failures DROP COLUMN provider_until;
 ALTER TABLE read_retries DROP COLUMN budget;
 ALTER TABLE read_retries DROP COLUMN worker;
 ALTER TABLE read_retries DROP COLUMN advanced;`

func TestSyncReservation(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := claim(t, db, register(t, db), 42)
	task = ok(db.Begin(ctx, task, "codex", t.TempDir(), baseline, "main"))
	task = ok(db.SaveSession(ctx, task, "original", nil))
	task = ok(db.StartTurn(ctx, task))
	if err := db.ConfirmExit(ctx, task); err != nil {
		t.Fatal(err)
	}
	task = ok(db.Finish(ctx, task, Outcome{PullRequest: 7, Branch: "topic", HeadSHA: head}))
	task = ok(db.Transition(ctx, task, "Blocked", "merge_conflict", "open"))
	target := strings.Repeat("7", 40)
	if err := db.AdvanceGitHubTarget(ctx, task, baseline, target); err != nil {
		t.Fatal(err)
	}
	reject := func(snapshot Task, tip, name string, limit int) {
		t.Helper()
		if _, err := db.BeginSync(ctx, snapshot, tip, name, true, limit); !errors.Is(err, ErrStale) {
			t.Fatalf("unsafe reservation: %v", err)
		}
	}
	reject(task, target, "other", 1)
	reject(task, strings.Repeat("8", 40), "codex", 1)
	reject(task, target, "codex", 0)
	paused := ok(db.SetControls(ctx, task, true, false))
	reject(paused, target, "codex", 1)
	task = ok(db.SetControls(ctx, paused, false, false))
	active := ok(db.BeginSync(ctx, task, target, "codex", true, 1))
	reject(task, target, "codex", 1)
	active = ok(db.SaveSession(ctx, active, "original", nil))
	active = ok(db.StartTurn(ctx, active))
	if _, err := db.StartTurn(ctx, active); !errors.Is(err, ErrStale) {
		t.Fatal("second prompt allowed")
	}
	if err := db.ConfirmExit(ctx, active); err != nil {
		t.Fatal(err)
	}
	// The original sync preview used v18 before private messages landed.
	if _, err := db.db.ExecContext(ctx, dropRetryPreview+"DROP TABLE review_inputs; DROP TRIGGER expire_run_messages; DROP TRIGGER expire_task_messages; DROP TABLE task_messages; PRAGMA user_version=18;"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	rows, err := ReadStatus(ctx, home, true, 42)
	if err != nil || len(rows) != 1 || rows[0].Phase != "Syncing" {
		t.Fatal(rows, err)
	}
	history, err := ReadHistory(ctx, home, 42, 1)
	if err != nil || len(history) != 1 || history[0].Phase != "Syncing" || history[0].Purpose != "sync" {
		t.Fatal(history, err)
	}
	db = openStore(t, home)
	var latest string
	if err := db.db.QueryRowContext(ctx, "SELECT fact FROM task_events ORDER BY id DESC LIMIT 1").Scan(&latest); err != nil || latest != "Syncing" {
		t.Fatal(latest, err)
	}
	restored := ok(db.Task(ctx, task.ProjectID, 42))
	if restored.SyncTarget != target || restored.RepairRounds != 1 || !restored.SyncCombined {
		t.Fatal(restored)
	}
	run, err := db.Recovery(ctx, restored)
	if err != nil || !run.Exited || run.Purpose != "sync" {
		t.Fatal(run, err)
	}
	blocked := ok(db.Reconcile(ctx, restored, run, Observation{Outcome: Outcome{Reason: "merge_conflict"}}))
	reject(blocked, target, "codex", 2)
}

func TestSyncRequiresExitProof(t *testing.T) {
	ctx, db := t.Context(), openStore(t, t.TempDir())
	task := trackedPR(t, db)
	target := strings.Repeat("7", 40)
	if err := db.AdvanceGitHubTarget(ctx, task, baseline, target); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginSync(ctx, task, target, "codex", false, 1); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
}

func TestSyncPreviewUpgrade(t *testing.T) {
	for _, layout := range []string{"18-messages", "18-sync", "18-retry", "19-sync", "19-other", "20-retry", "21-sync", "21-review", "22-review"} {
		t.Run(layout, func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			db := openStore(t, home)
			task := trackedPR(t, db)
			review := strings.HasSuffix(layout, "-review")
			session := "original"
			if review {
				ok := mustTask(t)
				session = "reviewer"
				task = ok(db.BeginRun(ctx, task, "review", "codex", t.TempDir()))
				task = ok(db.SaveSession(ctx, task, session, nil))
				var err error
				task, _, err = db.ReserveReviewTurn(ctx, task, "finding")
				if err != nil {
					t.Fatal(err)
				}
				if err := db.ConfirmExit(ctx, task); err != nil {
					t.Fatal(err)
				}
				task = ok(db.EndRun(ctx, task, "", "review_missing"))
			}
			r := platform.Revision{HeadSHA: task.HeadSHA, TargetSHA: "tip", Conflict: true, Verdict: "CHANGES_REQUESTED"}
			if err := db.ObserveStatus(ctx, task, 16, r, &platform.CI{HeadSHA: task.HeadSHA, State: "failed"}); err != nil {
				t.Fatal(err)
			}
			setup := ""
			retryState := strings.HasSuffix(layout, "-retry") || layout == "21-sync" || review
			if !retryState {
				setup = dropRetryPreview
			}
			if !review {
				setup += "DROP TABLE review_inputs;"
			}
			syncPreview := strings.HasSuffix(layout, "-sync")
			if syncPreview {
				setup += "INSERT INTO target_syncs SELECT id,task_id,'source','target',1 FROM runs;"
			} else {
				setup += "DROP TRIGGER sync_progress; DROP TABLE target_syncs;"
			}
			if layout == "18-sync" || layout == "18-retry" {
				setup += "DROP TRIGGER expire_run_messages; DROP TRIGGER expire_task_messages; DROP TABLE task_messages;"
			} else {
				setup += "INSERT INTO task_messages SELECT 'known',id,5,'binding',x'1234','queued' FROM runs WHERE role='Coder';"
			}
			if layout == "18-retry" {
				// This preview predated revision_status.
				setup += "DROP TRIGGER reset_revision_status; DROP TABLE revision_status;"
			}
			if retryState {
				setup += `INSERT INTO retry_requests SELECT id,version,'repair',2 FROM tasks;
INSERT INTO read_retries SELECT project_id,issue,id,version,head_sha,'baseline','temporary',2,500,3,1,1,450 FROM tasks;`
			}
			if _, err := db.db.ExecContext(ctx, setup+"PRAGMA user_version="+layout[:2]); err != nil {
				t.Fatal(err)
			}
			for i := range 3 {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				rows, err := ReadStatus(ctx, home, false, task.Issue)
				if err != nil || len(rows) != 1 || rows[0].Version != task.Version || rows[0].Review != "changes requested" || rows[0].CIState != "failed" || (rows[0].Mergeability == "conflict") != (layout != "18-retry") {
					t.Fatal(rows, err)
				}
				if i == 2 {
					break
				}
				db = openStore(t, home)
				var version int
				if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != currentSchemaVersion {
					t.Fatal(version, err)
				}
				saved, err := db.Task(ctx, task.ProjectID, task.Issue)
				if err != nil || saved.Version != task.Version || saved.SessionID != session || (saved.SyncTarget == "target" && saved.SyncCombined) != syncPreview {
					t.Fatal(saved, err)
				}
				history, err := db.ReviewInputs(ctx, saved)
				if err != nil || history["finding"] != review {
					t.Fatal(history, err)
				}
				query := "SELECT count(*) FROM task_messages WHERE state='queued' AND body=x'1234'"
				if layout == "18-sync" || layout == "18-retry" {
					query = "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='task_messages'"
				}
				if retryState {
					retry, err := db.ReadRetry(ctx, Retry{ProjectID: task.ProjectID, Issue: task.Issue, TaskID: task.ID, Version: task.Version, Head: task.HeadSHA})
					if err != nil || saved.RetryStep != "repair" || saved.RetryLimit != 2 || retry.ProviderUntil != 450 || retry.Due.UnixNano() != 500 {
						t.Fatal(retry, saved, err)
					}
				}
				var count int
				const installed = "SELECT count(*) FROM sqlite_schema WHERE (type='table' AND name='target_syncs') OR (type='trigger' AND name='sync_progress')"
				if err := db.db.QueryRowContext(ctx, installed).Scan(&count); err != nil || count != 2 {
					t.Fatal(count, err)
				}
				if syncPreview {
					const pair = "SELECT count(*) FROM target_syncs WHERE run_id=? AND task_id=? AND source='source' AND target='target' AND combined=1"
					if err := db.db.QueryRowContext(ctx, pair, task.RunID, task.ID).Scan(&count); err != nil || count != 1 {
						t.Fatal(count, err)
					}
				}
				if err := db.db.QueryRowContext(ctx, query).Scan(&count); err != nil || count != 1 {
					t.Fatal(count, err)
				}
				if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM pragma_foreign_key_check").Scan(&count); err != nil || count != 0 {
					t.Fatal(count, err)
				}
				var integrity string
				if err := db.db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
					t.Fatal(integrity, err)
				}
			}
		})
	}
}
