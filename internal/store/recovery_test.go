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

func TestRestartControlledExit(t *testing.T) {
	for _, mode := range []string{"pause", "cancel", "missing", "foreign", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
			db := openStore(t, home)
			run := ok(db.Begin(ctx, claim(t, db, register(t, db), 42), "agent", t.TempDir(), baseline, "main"))
			run = ok(db.SaveSession(ctx, run, "exact", map[string]string{"mode": "native"}))
			want := "interrupted"
			if mode == "revoked" {
				run = ok(db.StartTurn(ctx, run))
				if err := db.RevokeRun(ctx, run); err != nil {
					t.Fatal(err)
				}
				if _, err := db.StartTurn(ctx, run); !errors.Is(err, ErrStale) {
					t.Fatal("reserved another prompt", err)
				}
				want = "authorization"
			}
			controlled := ok(db.SetControls(ctx, run, mode != "cancel", mode == "cancel"))
			if mode != "missing" {
				if err := db.ConfirmExit(ctx, run); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "foreign" {
				if _, err := db.db.ExecContext(ctx, "UPDATE run_recovery SET writer='other'"); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = openStore(t, home)
			saved := ok(db.Task(ctx, run.ProjectID, 42))
			rows, err := ReadStatus(ctx, home, true, 42)
			if err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			if mode == "foreign" || mode == "missing" {
				checkTask(t, db, controlled)
				if rows[0].Status != "running" || rows[0].EndedAt != 0 {
					t.Fatal(rows)
				}
				return
			}
			if saved.RunID != run.RunID || saved.Reason != want || saved.Phase != "Blocked" || saved.Paused != controlled.Paused || saved.Cancelled != controlled.Cancelled || saved.Options["mode"] != "native" || rows[0].EndedAt == 0 || (rows[0].Status == "cancelled") != saved.Cancelled {
				t.Fatal(saved, rows)
			}
			checkTask(t, openStore(t, home), saved)
		})
	}
}
