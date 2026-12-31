package store

import (
	"errors"
	"strings"
	"testing"
)

func TestGrantReservation(t *testing.T) {
	for _, mode := range []string{"uncertain exit", "pause", "cancel", "restart"} {
		t.Run(mode, func(t *testing.T) {
			ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
			db := openStore(t, home)
			path := t.TempDir()
			id, err := db.Register(ctx, project(path))
			if err != nil || db.SetEnabled(ctx, path, true) != nil {
				t.Fatal("registration", err)
			}
			other := claim(t, db, id, 43)
			task := ok(db.Begin(ctx, claim(t, db, id, 42), "codex", t.TempDir(), baseline, "main"))
			task = ok(db.SaveSession(ctx, task, "original", nil))
			task = ok(db.StartTurn(ctx, task))
			if mode != "uncertain exit" {
				if err := db.ConfirmExit(ctx, task); err != nil {
					t.Fatal(err)
				}
			}
			task = ok(db.Finish(ctx, task, Outcome{PullRequest: 7, Branch: "topic", HeadSHA: head}))
			task = ok(db.Transition(ctx, task, "Blocked", "repair_limit", "open"))
			evidence := strings.Repeat("d", 64)
			if mode == "uncertain exit" {
				if _, err = db.GrantRepair(ctx, task, 0, evidence); !errors.Is(err, ErrStale) {
					t.Fatal(err)
				}
				return
			}
			second := openStore(t, home)
			replies := make(chan error, 2)
			for _, s := range []*Store{db, second} {
				go func() { _, e := s.GrantRepair(ctx, task, 0, evidence); replies <- e }()
			}
			a, b := <-replies, <-replies
			if a != nil {
				a, b = b, a
			}
			if a != nil || !errors.Is(b, ErrStale) {
				t.Fatal(a, b)
			}
			checkTask(t, db, other)
			db = openStore(t, home)
			if _, err = db.GrantRepair(ctx, task, 0, evidence); !errors.Is(err, ErrStale) {
				t.Fatal("lost reply replay", err)
			}
			task = ok(db.Task(ctx, id, 42))
			if task.Grant != evidence || task.RepairRounds != 0 {
				t.Fatal(task)
			}
			if mode != "restart" {
				task = ok(db.SetControls(ctx, task, mode == "pause", mode == "cancel"))
				if task.Grant != "" {
					t.Fatal("control retained grant")
				}
				return
			}
			task = ok(db.BeginRun(ctx, task, "repair", "codex", task.Workspace))
			if err = db.ConfirmStartupExit(ctx, task, StartupResumeLaunch); err != nil {
				t.Fatal(err)
			}
			task = ok(db.EndRun(ctx, task, "", StartupResumeLaunch))
			if task.Grant == "" || task.RepairRounds != 0 {
				t.Fatal("charged startup")
			}
			prior, err := db.Session(ctx, task, "Coder")
			if err != nil {
				t.Fatal(err)
			}
			task = ok(db.RetryRepair(ctx, task, prior))
			task = ok(db.SaveSession(ctx, task, prior.ID, prior.Options))
			started := ok(db.StartTurn(ctx, task))
			if started.Grant != "" || started.RepairRounds != 1 {
				t.Fatal(started)
			}
			if _, err = db.StartTurn(ctx, task); !errors.Is(err, ErrStale) {
				t.Fatal("prompt replay", err)
			}
			history, err := ReadHistory(ctx, home, 42, 10)
			if err != nil || len(history) != 3 || history[0].GrantsUsed != 1 || history[0].GrantState != "used" {
				t.Fatal(history, err)
			}
			status, err := ReadStatus(ctx, home, true, 42)
			if err != nil || len(status) != 1 || status[0].GrantsUsed != 1 || status[0].RepairRounds != 1 {
				t.Fatal(status, err)
			}
		})
	}
}

func TestGrantMigrationFrom15(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	db := openStore(t, home)
	task := trackedPR(t, db)
	if _, err := db.db.ExecContext(ctx, "DROP TABLE repair_grants; PRAGMA user_version=15"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Read-only clients must still work before a writer upgrades the database.
	status, err := ReadStatus(ctx, home, true, 42)
	if err != nil || len(status) != 1 || status[0].GrantState != "" {
		t.Fatal(status, err)
	}
	history, err := ReadHistory(ctx, home, 42, 10)
	if err != nil || len(history) != 1 || history[0].GrantsUsed != 0 {
		t.Fatal(history, err)
	}
	db = openStore(t, home)
	checkTask(t, db, task)
	var version int
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 16 {
		t.Fatal(version, err)
	}
}
