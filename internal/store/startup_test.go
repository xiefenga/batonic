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

func TestBetaRecoveryMigrations(t *testing.T) {
	for _, version := range []string{"13", "14"} {
		t.Run(version, func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			db := openStore(t, home)
			must := mustTask(t)
			project := register(t, db)
			task := claim(t, db, project, 42)
			if version == "14" {
				task.IssueDigest = strings.Repeat("a", 64)
			}
			run := must(db.Begin(ctx, task, "agent", t.TempDir(), baseline, "main"))
			run = must(db.SaveSession(ctx, run, "original", nil))
			run = must(db.StartTurn(ctx, run))
			if err := db.ConfirmExit(ctx, run); err != nil {
				t.Fatal(err)
			}
			blocked := must(db.Finish(ctx, run, Outcome{Reason: "ambiguous"}))
			fetch := must(db.Begin(ctx, claim(t, db, project, 43), "agent", t.TempDir(), baseline, "main"))
			fetch = must(db.Finish(ctx, fetch, Outcome{Reason: StartupFetch, FetchCategory: "transport", FetchDue: 9000}))
			// Recreate beta.2 (13) and beta.3 (14) without fetch exit evidence.
			setup := "DROP TRIGGER invalidate_read_retry; DROP TABLE read_retries; DROP TABLE fetch_failures; DELETE FROM run_recovery WHERE run_id IN (SELECT id FROM runs WHERE reason='startup_fetch');"
			if version == "13" {
				setup += "DROP TABLE coding_issues; DROP TABLE publication_effects;"
			}
			if _, err := db.db.ExecContext(ctx, setup+"PRAGMA user_version="+version); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			status, err := ReadStatus(ctx, home, true, 43)
			if err != nil || len(status) != 1 || status[0].FetchCategory != "" || status[0].FetchDue != 0 {
				t.Fatal(status, err)
			}
			for range 2 {
				db = openStore(t, home)
				var schema, effects int
				if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schema); err != nil || schema != currentSchemaVersion {
					t.Fatal(schema, err)
				}
				if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM publication_effects WHERE run_id=?", run.RunID).Scan(&effects); err != nil || effects != 1 {
					t.Fatal(effects, err)
				}
				checkTask(t, db, blocked)
				legacy := must(db.Task(ctx, project, 43))
				if legacy.RunID != fetch.RunID || legacy.FetchDue != 0 || legacy.FetchCategory != "" {
					t.Fatal(legacy)
				}
				if _, err := db.RetryFetch(ctx, legacy, baseline); !errors.Is(err, ErrStale) {
					t.Fatal("legacy fetch became retryable", err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
