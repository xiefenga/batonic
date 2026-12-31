package store

import (
	"errors"
	"strings"
	"testing"
)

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
