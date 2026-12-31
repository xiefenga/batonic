package store

import (
	"errors"
	"testing"
	"time"
)

func TestBackoffMigrationAndSnapshot(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := trackedPR(t, db)
	if _, err := db.db.ExecContext(ctx, "DROP TABLE task_backoff; DROP TABLE task_retries; PRAGMA user_version=14"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	checkTask(t, db, task)
	due := time.Now().Add(time.Minute)
	if err := db.SaveBackoff(ctx, task, 1, 2, due, false); err != nil {
		t.Fatal(err)
	}
	task = ok(db.Task(ctx, task.ProjectID, task.Issue))
	if task.Backoff != (Backoff{Attempt: 1, MaxRetries: 2, DueMillis: due.UnixMilli()}) {
		t.Fatal(task.Backoff)
	}
	if err := db.AdvanceBackoff(ctx, task); !errors.Is(err, ErrStale) {
		t.Fatal("disabled project", err)
	}
	if _, err := db.db.ExecContext(ctx, "INSERT INTO enabled_projects(project_id) VALUES(?)", task.ProjectID); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Task){
		func(c *Task) { c.Version++ }, func(c *Task) { c.RunID++ }, func(c *Task) { c.HeadSHA = baseline }, func(c *Task) { c.Backoff.Attempt++ },
	} {
		stale := task
		change(&stale)
		if err := db.AdvanceBackoff(ctx, stale); !errors.Is(err, ErrStale) {
			t.Fatal("stale advance", err)
		}
	}
	if err := db.AdvanceBackoff(ctx, task); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	saved := ok(db.Task(ctx, task.ProjectID, task.Issue))
	if !saved.Backoff.Advanced || saved.Backoff.DueMillis != 0 || saved.Backoff.Attempt != 1 {
		t.Fatal(saved.Backoff)
	}
	if err := db.AdvanceBackoff(ctx, task); !errors.Is(err, ErrStale) {
		t.Fatal("duplicate advance", err)
	}
	if err := db.SaveBackoff(ctx, saved, 2, 3, due, false); !errors.Is(err, ErrStale) {
		t.Fatal("increased budget", err)
	}
	if err := db.SaveBackoff(ctx, saved, 2, 2, due, false); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveBackoff(ctx, saved, 1, 2, due, false); !errors.Is(err, ErrStale) {
		t.Fatal("rewound attempts", err)
	}
	saved = ok(db.Task(ctx, task.ProjectID, task.Issue))
	if err := db.FinishBackoff(ctx, saved); err != nil {
		t.Fatal(err)
	}
	saved = ok(db.Task(ctx, task.ProjectID, task.Issue))
	if saved.Backoff != (Backoff{Advanced: true}) {
		t.Fatal(saved.Backoff)
	}
	if err := db.SaveBackoff(ctx, saved, 1, 3, due, false); err != nil {
		t.Fatal(err)
	}
	if !ok(db.Task(ctx, task.ProjectID, task.Issue)).Backoff.Advanced {
		t.Fatal("regular poll erased the advance receipt")
	}
	paused := ok(db.SetControls(ctx, saved, true, false))
	if paused.Backoff != (Backoff{}) {
		t.Fatal(paused.Backoff)
	}
	checkTask(t, db, paused)
}

func TestMigratePendingWorkerBackoff(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	tracked := trackedPR(t, db)
	pending := claim(t, db, tracked.ProjectID, 43)
	due := time.Now().Add(time.Minute)
	for _, task := range []Task{tracked, pending} {
		if err := db.SaveBackoff(ctx, task, 1, 2, due, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.db.ExecContext(ctx, "DROP TABLE fetch_failures; ALTER TABLE task_backoff DROP COLUMN pending_worker; PRAGMA user_version=15"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if rows, err := ReadStatus(ctx, home, true, 42); err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	db = openStore(t, home)
	for _, task := range []Task{tracked, pending} {
		saved := ok(db.Task(ctx, task.ProjectID, task.Issue))
		if saved.Backoff != (Backoff{Attempt: 1, MaxRetries: 2, DueMillis: due.UnixMilli(), PendingWorker: task.Pending}) {
			t.Fatal(saved.Backoff)
		}
	}
	if err := db.SaveBackoff(ctx, pending, 2, 2, due, false); !errors.Is(err, ErrStale) {
		t.Fatal("screening replaced the worker retry", err)
	}
	if err := db.SaveBackoff(ctx, pending, 2, 2, due, true); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateCompletedBlockedCheck(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := ok(db.Transition(ctx, trackedPR(t, db), "Blocked", "retry_exhausted", "open"))
	if err := db.SaveBackoff(ctx, task, 1, 1, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `UPDATE task_backoff SET advanced=1,attempt=0,max_retries=0,due_ms=0;
 DROP TABLE coding_issues;
 DROP TABLE publication_effects;
 PRAGMA user_version=16;`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	task.Version++
	checkTask(t, db, task)
}

func TestMigrateScheduledFetch(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := claim(t, db, register(t, db), 42)
	run := ok(db.Begin(ctx, task, "codex", t.TempDir(), baseline, "main"))
	failed := ok(db.Finish(ctx, run, Outcome{Reason: StartupFetch, FetchCategory: "transport", FetchDue: 9000}))
	if _, err := db.db.ExecContext(ctx, "DROP TABLE task_retries; DROP TABLE task_backoff; PRAGMA user_version=15"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if rows, err := ReadStatus(ctx, home, true, 42); err != nil || len(rows) != 1 || rows[0].FetchDue != 9000 {
		t.Fatal(rows, err)
	}
	db = openStore(t, home)
	checkTask(t, db, failed)
	if tasks, err := db.ListPoll(ctx, failed.ProjectID); err != nil || len(tasks) != 1 || tasks[0].FetchDue != 9000 {
		t.Fatal(tasks, err)
	}
}
