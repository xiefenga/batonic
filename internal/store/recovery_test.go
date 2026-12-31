package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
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

func TestLegacyPublicationProof(t *testing.T) {
	for _, mode := range []string{"legacy", "no exit", "revoked", "pause", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, ok := t.Context(), mustTask(t)
			db := openStore(t, t.TempDir())
			task := claim(t, db, register(t, db), 42)
			digest := strings.Repeat("a", 64)
			if mode == "revoked" {
				task.IssueDigest = "id:" + strings.Repeat("0", 61)
			}
			run := ok(db.Begin(ctx, task, "agent", t.TempDir(), baseline, "main"))
			run = ok(db.SaveSession(ctx, run, "exact", map[string]string{"mode": "native"}))
			run = ok(db.StartTurn(ctx, run))
			if err := db.RevokeRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			if mode != "no exit" {
				if err := db.ConfirmExit(ctx, run); err != nil {
					t.Fatal(err)
				}
			}
			blocked := ok(db.Finish(ctx, run, Outcome{Reason: "authorization"}))
			if _, err := db.RecoverPublication(ctx, blocked, "topic", head, digest, baseline, 0); !errors.Is(err, ErrStale) {
				t.Fatal(err)
			}
			tip := strings.Repeat("c", 40)
			if err := db.AdvanceGitHubTarget(ctx, blocked, baseline, tip); err != nil {
				t.Fatal(err)
			}
			if _, err := db.RecoverPublication(ctx, blocked, "topic", head, digest, tip, 0); !errors.Is(err, ErrStale) {
				t.Fatal("authorization allowed a writer", err)
			}
			if mode == "pause" || mode == "cancel" {
				blocked = ok(db.SetControls(ctx, blocked, mode == "pause", mode == "cancel"))
			}
			pr := platform.PullRequest{Number: 7, Branch: "topic", HeadSHA: head, Target: "main"}
			identity := "id:" + strings.Repeat("1", 61)
			linked, err := db.ReauthorizeChange(ctx, blocked, pr, tip, tip, identity)
			if mode != "legacy" {
				if !errors.Is(err, ErrStale) {
					t.Fatal(err)
				}
				return
			}
			if err != nil || linked.RunID != run.RunID || linked.Phase != "Reviewing" || linked.PullRequest != 7 || linked.RepairRounds != blocked.RepairRounds {
				t.Fatal(linked, err)
			}
			checkTask(t, db, linked)
			var intact bool
			err = db.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs r JOIN pending_actions a ON a.task_id=r.task_id WHERE r.id=? AND r.reason='authorization' AND r.status='blocked' AND r.pull_request=0 AND a.kind='observe')`, run.RunID).Scan(&intact)
			if err != nil || !intact {
				t.Fatal("lost history or observation", err)
			}
			if _, err := db.ReauthorizeChange(ctx, blocked, pr, tip, tip, identity); !errors.Is(err, ErrStale) {
				t.Fatal("duplicate", err)
			}
		})
	}
}

func TestLatePublicationRequiresBothExits(t *testing.T) {
	t.Run("running", func(t *testing.T) { checkLatePublication(t, false) })
	t.Run("blocked", func(t *testing.T) { checkLatePublication(t, true) })
}

func checkLatePublication(t *testing.T, delayed bool) {
	ctx, ok := t.Context(), mustTask(t)
	db := openStore(t, t.TempDir())
	task := claim(t, db, register(t, db), 42)
	task.IssueDigest = strings.Repeat("a", 64)
	run := ok(db.Begin(ctx, task, "agent", t.TempDir(), baseline, "main"))
	run = ok(db.SaveSession(ctx, run, "exact", nil))
	run = ok(db.StartTurn(ctx, run))
	if err := db.ConfirmExit(ctx, run); err != nil {
		t.Fatal(err)
	}
	blocked := ok(db.Finish(ctx, run, Outcome{Reason: "uncertain", Branch: "topic", HeadSHA: head}))
	active := ok(db.RecoverPublication(ctx, blocked, "topic", head, task.IssueDigest, baseline, 0))
	late := Outcome{PullRequest: 7, Branch: "topic", HeadSHA: head}
	adopt := func() (Task, error) {
		if delayed {
			return db.Confirm(ctx, active, late.PullRequest, late.Branch, late.HeadSHA)
		}
		return db.Finish(ctx, active, late)
	}
	reject := func() {
		t.Helper()
		if _, err := adopt(); !errors.Is(err, ErrStale) {
			t.Fatal("accepted unverified run", err)
		}
	}
	if !delayed {
		reject()
	}
	if err := db.ConfirmExit(ctx, active); err != nil {
		t.Fatal(err)
	}
	if delayed {
		active = ok(db.Finish(ctx, active, Outcome{Reason: "ambiguous", Branch: "topic", HeadSHA: head}))
		for _, exited := range []int{0, 1} {
			if _, err := db.db.ExecContext(ctx, "UPDATE run_recovery SET exited=? WHERE run_id=?", exited, active.RunID); err != nil {
				t.Fatal(err)
			}
			if exited == 0 {
				reject()
			}
		}
	}
	mutate := func(query string) {
		t.Helper()
		if _, err := db.db.ExecContext(ctx, query, run.RunID); err != nil {
			t.Fatal(err)
		}
	}
	mutate("UPDATE run_recovery SET exited=0 WHERE run_id=?")
	reject()
	mutate("UPDATE run_recovery SET exited=1 WHERE run_id=?")
	mutate("UPDATE runs SET session_id='different' WHERE id=?")
	reject()
	mutate("UPDATE runs SET session_id='exact' WHERE id=?")
	saved := ok(adopt())
	if saved.Phase != "Reviewing" || saved.Turns != 0 || saved.PullRequest != 7 {
		t.Fatal(saved)
	}
	reject()
}
