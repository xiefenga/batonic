package store

import (
	"errors"
	"strings"
	"testing"
)

func TestOrphanOwners(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	project := register(t, db)
	for i, key := range []string{"gone", "alive", "paused", "cancelled", "", "write"} {
		task := ok(db.Begin(ctx, claim(t, db, project, int64(42+i)), "agent", t.TempDir(), baseline, "main"))
		if key != "" {
			if err := db.RecordTree(ctx, task, key); err != nil {
				t.Fatal(err)
			}
		}
		task = ok(db.SaveSession(ctx, task, "original", nil))
		task = ok(db.StartTurn(ctx, task))
		if key == "write" {
			if err := db.RecordWriteAccess(ctx, task); err != nil {
				t.Fatal(err)
			}
		}
		if i == 2 || i == 3 {
			ok(db.SetControls(ctx, task, i == 2, i == 3))
		}
	}
	pending := claim(t, db, project, 50)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	probe := func(key string) bool { return key != "alive" }
	if err := db.RecoverOwners(ctx, probe); err != nil {
		t.Fatal(err)
	}
	for i, exited := range []bool{true, false, true, true, false, true} {
		task := ok(db.Task(ctx, project, int64(42+i)))
		proof, err := db.Recovery(ctx, task)
		if err != nil || i == 5 && task.Reason != "uncertain" || proof.Exited != exited || task.Paused != (i == 2) || task.Cancelled != (i == 3) || (!exited && task.Reason != "termination_unconfirmed") {
			t.Fatal(task, proof, err)
		}
		if err := db.RecoverOwners(ctx, probe); err != nil {
			t.Fatal(err)
		}
		checkTask(t, db, task)
	}
	orphan := ok(db.Task(ctx, project, 47))
	digest := strings.Repeat("a", 64)
	if _, err := db.RecoverPublication(ctx, orphan, "topic", head, digest, baseline, 0); !errors.Is(err, ErrStale) {
		t.Fatal("replayed outstanding push", err)
	}
	linked := ok(db.RecoverPublication(ctx, orphan, "topic", head, digest, baseline, 7))
	if linked.Phase != "Reviewing" || linked.RunID != orphan.RunID {
		t.Fatal(linked)
	}
	checkTask(t, db, pending)
	if err := db.RecoverOwners(ctx, func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if task := ok(db.Task(ctx, project, 43)); task.Reason != "interrupted" {
		t.Fatal(task)
	}
}

func TestDaemonRestartBudget(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	for i := range 5 {
		db := openStore(t, home)
		lost, err := db.StartDaemon(ctx, true)
		if (err != nil) != (i == 4) || lost != (i >= 2) {
			t.Fatal(i, lost, err)
		}
		if i == 0 {
			if err = db.StopDaemon(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOwnershipUpgrade(t *testing.T) {
	for name, drop := range map[string]string{
		"revision":  "DROP TABLE run_owners; DROP TABLE daemon_starts;",
		"ownership": "DROP TRIGGER reset_revision_status; DROP TABLE revision_status;",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
			db := openStore(t, home)
			task := ok(db.Begin(ctx, claim(t, db, register(t, db), 42), "agent", t.TempDir(), baseline, "main"))
			if err := db.RecordTree(ctx, task, "group"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.db.ExecContext(ctx, drop+" PRAGMA user_version=17;"); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if rows, err := ReadStatus(ctx, home, true, 42); err != nil || len(rows) != 1 || rows[0].RunID != task.RunID {
					t.Fatal(rows, err)
				}
				if history, err := ReadHistory(ctx, home, 42, 1); err != nil || len(history) != 1 || history[0].ID != task.RunID {
					t.Fatal(history, err)
				}
				db = openStore(t, home)
				if err := db.RecoverOwners(ctx, func(key string) bool { return key == "group" }); err != nil {
					t.Fatal(err)
				}
				got := ok(db.Task(ctx, task.ProjectID, 42))
				want := "termination_unconfirmed"
				if name == "ownership" {
					want = "interrupted"
				}
				if got.Reason != want {
					t.Fatal(got)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestPausedQuarantineExit(t *testing.T) {
	for _, want := range []string{"interrupted", "uncertain", "authorization"} {
		t.Run(want, func(t *testing.T) {
			ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
			db := openStore(t, home)
			run := ok(db.Begin(ctx, claim(t, db, register(t, db), 42), "agent", t.TempDir(), baseline, "main"))
			if err := db.RecordTree(ctx, run, "group"); err != nil {
				t.Fatal(err)
			}
			run = ok(db.SaveSession(ctx, run, "session", nil))
			run = ok(db.StartTurn(ctx, run))
			if want != "interrupted" {
				if err := db.RecordWriteAccess(ctx, run); err != nil {
					t.Fatal(err)
				}
			}
			if want == "authorization" {
				if err := db.RevokeRun(ctx, run); err != nil {
					t.Fatal(err)
				}
			}
			db = openStore(t, home)
			if err := db.RecoverOwners(ctx, func(string) bool { return false }); err != nil {
				t.Fatal(err)
			}
			blocked := ok(db.Task(ctx, run.ProjectID, 42))
			if blocked.Reason != "termination_unconfirmed" {
				t.Fatal(blocked)
			}
			paused := ok(db.SetControls(ctx, blocked, true, false))
			db = openStore(t, home)
			if err := db.RecoverOwners(ctx, func(string) bool { return true }); err != nil {
				t.Fatal(err)
			}
			got := ok(db.Task(ctx, run.ProjectID, 42))
			history, err := ReadHistory(ctx, home, 42, 1)
			if err != nil || len(history) != 1 || history[0].Reason != want || !got.Paused || got.Reason != want || got.Version != paused.Version+1 {
				t.Fatal(got, history, err)
			}
			if err := db.RecoverOwners(ctx, func(string) bool { return true }); err != nil {
				t.Fatal(err)
			}
			checkTask(t, db, got)
		})
	}
}
