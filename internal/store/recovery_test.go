package store

import (
	"errors"
	"testing"
)

func TestRecoveryMigration(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	db := openStore(t, home)
	ok := mustTask(t)
	task := trackedPR(t, db)
	pending := claim(t, db, task.ProjectID, 43)
	active := ok(db.BeginRun(ctx, task, "review", "codex", t.TempDir()))
	active = ok(db.SaveSession(ctx, active, "review-A", nil))
	active = ok(db.StartTurn(ctx, active))
	if _, err := db.db.ExecContext(ctx, "DROP TABLE run_recovery; PRAGMA user_version=9"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	checkTask(t, db, active)
	checkTask(t, db, pending)
	tasks, err := db.ListPoll(ctx, task.ProjectID)
	if err != nil || len(tasks) != 2 {
		t.Fatal(tasks, err)
	}
	if err = db.ConfirmExit(ctx, active); !errors.Is(err, ErrStale) {
		t.Fatal("transferred supervisor", err)
	}
	r, err := db.Recovery(ctx, active)
	if err != nil || r.Exited || r.Observed {
		t.Fatal(r, err)
	}
	observation := Observation{Verdict: "APPROVED", CI: "passed", IssueState: "OPEN"}
	forged := r
	forged.Exited = true
	if _, err = db.Reconcile(ctx, active, forged, observation); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	blocked := ok(db.Reconcile(ctx, active, r, observation))
	if blocked.Reason != "termination_unconfirmed" || blocked.CIState != "passed" || blocked.SessionID != "review-A" {
		t.Fatal(blocked)
	}
	if _, err = db.Reconcile(ctx, active, r, observation); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
}
