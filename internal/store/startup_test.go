package store

import (
	"errors"
	"strings"
	"testing"
)

func TestConcurrentStartupRetry(t *testing.T) {
	home, ctx := t.TempDir(), t.Context()
	a, b := openStore(t, home), openStore(t, home)
	task, err := a.Begin(ctx, claim(t, a, register(t, a), 42), "agent", t.TempDir(), baseline, "main")
	if err != nil {
		t.Fatal(err)
	}
	failed, err := a.Finish(ctx, task, Outcome{Reason: StartupLaunch})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.RetryStartup(ctx, failed, false, Session{}); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for _, db := range []*Store{a, b} {
		go func() {
			_, err := db.RetryStartup(ctx, failed, true, Session{})
			results <- err
		}()
	}
	var wins int
	for range 2 {
		if err := <-results; err == nil {
			wins++
		} else if !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
	}
	var history int
	err = a.db.QueryRowContext(ctx, `SELECT count(*) FROM runs WHERE id=? AND ended_at IS NOT NULL AND status='blocked' AND reason='startup_launch' AND turns=0 AND session_id=''`, failed.RunID).Scan(&history)
	if err != nil || wins != 1 || history != 1 {
		t.Fatal(err, wins, history)
	}
}

func TestStartupRequiresEndedRun(t *testing.T) {
	ctx := t.Context()
	db := openStore(t, t.TempDir())
	task, err := db.Begin(ctx, claim(t, db, register(t, db), 42), "agent", t.TempDir(), baseline, "main")
	if err != nil {
		t.Fatal(err)
	}
	failed, err := db.Finish(ctx, task, Outcome{Reason: StartupLaunch})
	if err != nil {
		t.Fatal(err)
	}
	for _, update := range []string{"ended_at=NULL", "ended_at=1,turns=1", "turns=0,session_id='opaque'", "session_id='',reason='uncertain'", "reason='termination_unconfirmed'", "reason='startup_launch',role='Reviewer'"} {
		if _, err := db.db.ExecContext(ctx, "UPDATE runs SET "+update); err != nil {
			t.Fatal(err)
		}
		if _, err := db.RetryStartup(ctx, failed, true, Session{}); !errors.Is(err, ErrStale) {
			t.Fatal(update, err)
		}
	}
}

func TestStartupRequiresExactReviewer(t *testing.T) {
	ctx, ok := t.Context(), mustTask(t)
	db := openStore(t, t.TempDir())
	initial := trackedPR(t, db)
	prior := Session{Agent: "codex", Workspace: t.TempDir(), ID: "reviewer", Options: map[string]string{"mode": "reader"}}
	task := ok(db.BeginRun(ctx, initial, "review", prior.Agent, prior.Workspace))
	task = ok(db.SaveSession(ctx, task, prior.ID, prior.Options))
	task = ok(db.StartTurn(ctx, task))
	task = ok(db.EndRun(ctx, task, head, ""))
	task = ok(db.BeginRun(ctx, task, "repair", initial.Agent, initial.Workspace))
	task = ok(db.SaveSession(ctx, task, initial.SessionID, initial.Options))
	task = ok(db.StartTurn(ctx, task))
	task = ok(db.EndRun(ctx, task, strings.Repeat("b", 40), ""))
	task = ok(db.BeginRun(ctx, task, "review", prior.Agent, prior.Workspace))
	failed := ok(db.EndRun(ctx, task, "", StartupResumeSession))
	for _, bad := range []Session{{}, {Agent: prior.Agent, Workspace: prior.Workspace, ID: "other", Options: prior.Options}, {Agent: prior.Agent, Workspace: prior.Workspace, ID: prior.ID, Options: map[string]string{"mode": "write"}}} {
		if _, err := db.RetryStartup(ctx, failed, false, bad); !errors.Is(err, ErrStale) {
			t.Fatal("accepted changed session", err)
		}
	}
	retry := ok(db.RetryStartup(ctx, failed, false, prior))
	if _, err := db.SaveSession(ctx, retry, "other", prior.Options); !errors.Is(err, ErrStale) {
		t.Fatal("accepted replacement session", err)
	}
	retry = ok(db.SaveSession(ctx, retry, prior.ID, prior.Options))
	retry = ok(db.StartTurn(ctx, retry))
	if retry.RepairRounds != 1 || retry.Turns != 1 || !retry.Reviewed {
		t.Fatal(retry)
	}
}

func TestRepairRetryProof(t *testing.T) {
	for _, change := range []string{"missing exit", "wrong writer", "turn", "uncertain", "permission", "lost session", "observed", "options", "valid"} {
		t.Run(change, func(t *testing.T) {
			ctx, ok := t.Context(), mustTask(t)
			db := openStore(t, t.TempDir())
			initial := trackedPR(t, db)
			active := ok(db.BeginRun(ctx, initial, "repair", initial.Agent, initial.Workspace))
			if change != "missing exit" {
				if err := db.ConfirmExit(ctx, active); err != nil {
					t.Fatal(err)
				}
			}
			reason := "session"
			if change == "permission" || change == "uncertain" {
				reason = change
			}
			failed := ok(db.EndRun(ctx, active, "", reason))
			prior := Session{ID: initial.SessionID, Agent: initial.Agent, Workspace: initial.Workspace, Options: initial.Options}
			switch change {
			case "wrong writer":
				_, err := db.db.ExecContext(ctx, "UPDATE run_recovery SET writer='other'")
				if err != nil {
					t.Fatal(err)
				}
			case "turn":
				_, err := db.db.ExecContext(ctx, "UPDATE runs SET turns=1 WHERE id=?", failed.RunID)
				if err != nil {
					t.Fatal(err)
				}
			case "lost session":
				_, err := db.db.ExecContext(ctx, "UPDATE runs SET session_id='' WHERE id=?", initial.RunID)
				if err != nil {
					t.Fatal(err)
				}
			case "observed":
				_, err := db.db.ExecContext(ctx, "UPDATE run_recovery SET observed=1")
				if err != nil {
					t.Fatal(err)
				}
			case "options":
				prior.Options = nil
			}
			if _, err := db.RetryStartup(ctx, failed, true, prior); !errors.Is(err, ErrStale) {
				t.Fatal("switched to implementation")
			}
			next, err := db.RetryRepair(ctx, failed, prior)
			if change != "valid" {
				if !errors.Is(err, ErrStale) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			proof, err := db.Recovery(ctx, next)
			if err != nil || proof.Purpose != "retry_repair" || proof.Role != "Coder" || next.RepairRounds != 0 {
				t.Fatal(proof, err)
			}
		})
	}
}

func TestFetchReservation(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	a, b := openStore(t, home), openStore(t, home)
	run, err := a.Begin(ctx, claim(t, a, register(t, a), 42), "agent", t.TempDir(), baseline, "main")
	if err != nil {
		t.Fatal(err)
	}
	failed, err := a.Finish(ctx, run, Outcome{Reason: StartupFetch, FetchCategory: "transport", FetchDue: 9000})
	if err != nil {
		t.Fatal(err)
	}
	tip := strings.Repeat("d", 40)
	var ended int64
	if err := a.db.QueryRowContext(ctx, "SELECT ended_at FROM runs WHERE id=?", run.RunID).Scan(&ended); err != nil {
		t.Fatal(err)
	}
	for _, exit := range []int{0, 1} {
		if _, err := a.db.ExecContext(ctx, "UPDATE run_recovery SET exited=? WHERE run_id=?", exit, run.RunID); err != nil {
			t.Fatal(err)
		}
		if exit == 0 {
			if _, err := a.RetryFetch(ctx, failed, tip); !errors.Is(err, ErrStale) {
				t.Fatal("missing exit proof", err)
			}
		}
	}
	results := make(chan error, 2)
	for _, db := range []*Store{a, b} {
		go func() { _, err := db.RetryFetch(ctx, failed, tip); results <- err }()
	}
	var wins int
	for range 2 {
		if err := <-results; err == nil {
			wins++
		} else if !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
	}
	current, err := openStore(t, home).Task(ctx, failed.ProjectID, 42)
	if err != nil || wins != 1 || current.BaselineSHA != tip || current.FetchAttempt != 1 || current.FetchDue != 0 || current.Phase != "Coding" {
		t.Fatal(current, wins, err)
	}
	var intact bool
	err = a.db.QueryRowContext(ctx, `SELECT baseline_sha=? AND ended_at=? AND status='blocked' AND reason='startup_fetch' FROM runs WHERE id=?`, baseline, ended, run.RunID).Scan(&intact)
	if err != nil || !intact {
		t.Fatal("failed run changed", err)
	}
}
