package store

import "testing"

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
