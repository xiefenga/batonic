package store

import (
	"errors"
	"reflect"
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
	const noMessages = "DROP TRIGGER expire_run_messages; DROP TRIGGER expire_task_messages; DROP TABLE task_messages;"
	const noOwners = "DROP TABLE run_owners; DROP TABLE daemon_starts;"
	const noDeadlines = "ALTER TABLE read_retries DROP COLUMN provider_until; ALTER TABLE fetch_failures DROP COLUMN provider_until;"
	const noRequests = noDeadlines + `DROP TRIGGER retire_request; DROP TABLE retry_requests;
 ALTER TABLE read_retries DROP COLUMN budget;
 ALTER TABLE read_retries DROP COLUMN worker;
 ALTER TABLE read_retries DROP COLUMN advanced;`
	const review = "INSERT INTO review_inputs VALUES(1,'fixture');"
	for name, setup := range map[string]string{
		"ids18":       noOwners + "CREATE TABLE run_owners(run_id INTEGER REFERENCES runs(id)); INSERT INTO run_owners SELECT id FROM runs; PRAGMA user_version=18;",
		"revision":    noMessages + noOwners + "PRAGMA user_version=17;",
		"ownership17": noMessages + "DROP TRIGGER reset_revision_status; DROP TABLE revision_status; PRAGMA user_version=17;",
		"ownership18": noMessages + "PRAGMA user_version=18;",
		"ownership19": noRequests + "PRAGMA user_version=19;",
		"main19":      noOwners + noDeadlines + "PRAGMA user_version=19;",
		"ownership23": "DROP TABLE pending_gitlab_discussions; DROP TABLE review_submissions; INSERT INTO target_syncs SELECT id,task_id,'source','target',1 FROM runs; PRAGMA user_version=23;",
		"ownership22": "PRAGMA user_version=22;",
		"main22":      noOwners + review + "INSERT INTO target_syncs SELECT id,task_id,'source','target',1 FROM runs; PRAGMA user_version=22;",
		"ownership21": "PRAGMA user_version=21;",
		"main21":      noOwners + review + "PRAGMA user_version=21;",
		"main20":      noOwners + "PRAGMA user_version=20;",
		"messages18":  noOwners + "PRAGMA user_version=18;",
		"review18":    noMessages + noOwners + review + "PRAGMA user_version=18;",
		"review19":    noOwners + review + "PRAGMA user_version=19;",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
			db := openStore(t, home)
			task := ok(db.Begin(ctx, claim(t, db, register(t, db), 42), "agent", t.TempDir(), baseline, "main"))
			if err := db.RecordTree(ctx, task, "group"); err != nil {
				t.Fatal(err)
			}
			withMessages := name == "messages18" || name == "review19" || name == "ownership19" || name == "ownership21" || name == "ownership22" || name == "ownership23" || strings.HasPrefix(name, "main")
			if withMessages {
				if _, err := db.db.ExecContext(ctx, `INSERT INTO task_messages VALUES
 ('first',?,1,'binding',NULL,'delivered'),('second',?,2,'binding',x'010203','queued')`, task.RunID, task.RunID); err != nil {
					t.Fatal(err)
				}
			}
			withSync := name == "main22" || name == "ownership23"
			if !withSync {
				setup = "DROP TRIGGER sync_progress; DROP TABLE target_syncs;" + setup
			}
			withReview := strings.HasPrefix(name, "review") || name == "main21" || withSync || name == "ownership22"
			if name == "ownership22" || name == "ownership23" {
				setup = review + setup
			}
			if !withReview {
				setup = "DROP TABLE review_inputs;" + setup
			}
			if _, err := db.db.ExecContext(ctx, setup); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for pass := range 2 {
				if rows, err := ReadStatus(ctx, home, true, 42); err != nil || len(rows) != 1 || rows[0].RunID != task.RunID {
					t.Fatal(rows, err)
				}
				if history, err := ReadHistory(ctx, home, 42, 1); err != nil || len(history) != 1 || history[0].ID != task.RunID {
					t.Fatal(history, err)
				}
				db = openStore(t, home)
				var count int
				if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('revision_status','task_messages','run_owners','daemon_starts','retry_requests','review_inputs','target_syncs')").Scan(&count); err != nil || count != 7 {
					t.Fatal(count, err)
				}
				if withSync {
					var target string
					if err := db.db.QueryRowContext(ctx, "SELECT target FROM target_syncs WHERE run_id=?", task.RunID).Scan(&target); err != nil || target != "target" {
						t.Fatal("sync data lost", err)
					}
				}
				if withReview {
					var digest string
					if err := db.db.QueryRowContext(ctx, "SELECT digest FROM review_inputs WHERE run_id=1").Scan(&digest); err != nil || digest != "fixture" {
						t.Fatal("review data lost", err)
					}
				}
				if withMessages {
					if state, err := MessageState(ctx, home, "first"); err != nil || state != "delivered" {
						t.Fatal(state, err)
					}
					var preserved bool
					if err := db.db.QueryRowContext(ctx, `SELECT CASE WHEN ?=0 THEN state='queued' AND body=x'010203' ELSE state='expired' AND body IS NULL END FROM task_messages WHERE id='second'`, pass).Scan(&preserved); err != nil || !preserved {
						t.Fatal("message retention", err)
					}
				}
				if err := db.RecoverOwners(ctx, func(key string) bool {
					if name == "ids18" {
						t.Fatal("probed an unbound preview run")
					}
					return key == "group"
				}); err != nil {
					t.Fatal(err)
				}
				got := ok(db.Task(ctx, task.ProjectID, 42))
				want := "termination_unconfirmed"
				if strings.HasPrefix(name, "ownership") {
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

func TestPausedOrphanWrite(t *testing.T) {
	t.Run("probe exit", func(t *testing.T) { pausedOrphanWrite(t, false) })
	t.Run("recorded exit", func(t *testing.T) { pausedOrphanWrite(t, true) })
}

func pausedOrphanWrite(t *testing.T, recorded bool) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	run := ok(db.Begin(ctx, claim(t, db, register(t, db), 42), "agent", t.TempDir(), baseline, "main"))
	if err := db.RecordTree(ctx, run, "group"); err != nil {
		t.Fatal(err)
	}
	run = ok(db.SaveSession(ctx, run, "session", nil))
	run = ok(db.StartTurn(ctx, run))
	if err := db.RecordWriteAccess(ctx, run); err != nil {
		t.Fatal(err)
	}
	ok(db.SetControls(ctx, run, true, false))
	if recorded {
		if err := db.ConfirmExit(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	db = openStore(t, home)
	if err := db.RecoverOwners(ctx, func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	got := ok(db.Task(ctx, run.ProjectID, 42))
	if !got.Paused || got.Reason != "uncertain" {
		t.Error(got)
	}
	// Even a database sealed by the previous recovery path as interrupted
	// must not authorize another initial publication.
	if _, err := db.db.ExecContext(ctx, "UPDATE tasks SET reason='interrupted'; UPDATE runs SET reason='interrupted'"); err != nil {
		t.Fatal(err)
	}
	got = ok(db.SetControls(ctx, ok(db.Task(ctx, run.ProjectID, 42)), false, false))
	if _, err := db.ResumeCoding(ctx, got); !errors.Is(err, ErrStale) {
		t.Fatal("replayed possible write", err)
	}
}

func TestCancelledQuarantineExit(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	run := ok(db.Begin(ctx, claim(t, db, register(t, db), 42), "agent", t.TempDir(), baseline, "main"))
	if err := db.RecordTree(ctx, run, "group"); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	if err := db.RecoverOwners(ctx, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	cancelled := ok(db.SetControls(ctx, ok(db.Task(ctx, run.ProjectID, 42)), false, true))
	for _, empty := range []bool{false, true, true} {
		if err := db.RecoverOwners(ctx, func(string) bool { return empty }); err != nil {
			t.Fatal(err)
		}
		rows, err := ReadStatus(ctx, home, false, 0)
		if err != nil || (len(rows) == 0) != empty {
			t.Fatal(rows, err)
		}
		if !empty {
			checkTask(t, db, cancelled)
		}
	}
	history, err := ReadHistory(ctx, home, 42, 1)
	if err != nil || len(history) != 1 || !history[0].Cancelled || history[0].Status != "cancelled" || history[0].Reason == "termination_unconfirmed" || history[0].Block == "termination_unconfirmed" {
		t.Fatal(history, err)
	}
}

func TestRepairAdmissionTarget(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	initial := trackedPR(t, db)
	run := ok(db.BeginRun(ctx, initial, "review", "codex", t.TempDir()))
	run = ok(db.SaveSession(ctx, run, "review", nil))
	run = ok(db.StartTurn(ctx, run))
	run = ok(db.EndRun(ctx, run, head, ""))
	run = ok(db.BeginRun(ctx, run, "repair", initial.Agent, initial.Workspace))
	if err := db.RecordTree(ctx, run, "first"); err != nil {
		t.Fatal(err)
	}
	run = ok(db.SaveSession(ctx, run, initial.SessionID, initial.Options))
	tip := strings.Repeat("c", 40)
	if err := db.AdvanceGitHubTarget(ctx, run, baseline, tip); err != nil {
		t.Fatal(err)
	}
	run = ok(db.StartTurn(ctx, run))
	db = openStore(t, home)
	if err := db.RecoverOwners(ctx, func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	blocked := ok(db.Task(ctx, run.ProjectID, 42))
	if saved, err := db.RepairTarget(ctx, blocked); err != nil || saved != tip {
		t.Fatal(saved, err)
	}
	resumed := ok(db.ResumeRepair(ctx, blocked, tip))
	if err := db.AdvanceGitHubTarget(ctx, resumed, tip, strings.Repeat("d", 40)); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordTree(ctx, resumed, "second"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartTurn(ctx, resumed); !errors.Is(err, ErrStale) {
		t.Fatal("accepted target movement", err)
	}
	if saved, err := db.RepairTarget(ctx, resumed); err != nil || saved != tip || resumed.RepairRounds != 1 {
		t.Fatal(saved, err)
	}
}

func TestCertifiedOrphanRevocation(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	run := ok(db.Begin(ctx, claim(t, db, register(t, db), 42), "agent", t.TempDir(), baseline, "main"))
	if err := db.RecordTree(ctx, run, "group"); err != nil {
		t.Fatal(err)
	}
	run = ok(db.SaveSession(ctx, run, "session", nil))
	run = ok(db.StartTurn(ctx, run))
	if err := db.RecordWriteAccess(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := db.RevokeRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := db.ConfirmExit(ctx, run); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		db = openStore(t, home)
		if err := db.RecoverOwners(ctx, func(string) bool { t.Fatal("probed certified writer"); return false }); err != nil {
			t.Fatal(err)
		}
		got := ok(db.Task(ctx, run.ProjectID, 42))
		if got.Phase != "Blocked" || got.Reason != "authorization" || got.Version != run.Version+1 {
			t.Fatal(got)
		}
	}
}

func TestOwnershipUpgradeFromMain27(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	db := openStore(t, home)
	task := mustTask(t)(db.Transition(ctx, trackedPR(t, db), "AwaitingMerge", "", ""))
	write := waitingWrite(task)
	if err := db.BindMerger(ctx, task.ProjectID, write.Identity, MergerBinding{BotID: write.Identity.MergerID, Generation: "original"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.WaitForMerge(ctx, task, write, baseline, "original"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, "INSERT INTO enabled_projects VALUES(?)", task.ProjectID); err != nil {
		t.Fatal(err)
	}
	if err := db.SetAutoMergeConsent(ctx, task, 0, "squash", true); err != nil {
		t.Fatal(err)
	}
	original, err := db.WaitingMerges(ctx, task.ProjectID, task.Target)
	if err != nil || len(original) != 1 {
		t.Fatal(original, err)
	}
	if _, err := db.db.ExecContext(ctx, "DROP TABLE run_owners; DROP TABLE daemon_starts; PRAGMA user_version=27;"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		rows, err := ReadStatus(ctx, home, true, task.Issue)
		if err != nil || len(rows) != 1 || rows[0].MergeState != "waiting" {
			t.Fatal(rows, err)
		}
		db = openStore(t, home)
		checkTask(t, db, task)
		saved, err := db.WaitingMerges(ctx, task.ProjectID, task.Target)
		if err != nil || !reflect.DeepEqual(saved, original) {
			t.Fatal(saved, err)
		}
		choice, rev, err := db.AutoMergeConsent(ctx, task)
		if err != nil || rev != 1 || choice.OptIn == nil || choice.OptIn.Method != "squash" {
			t.Fatal(choice, rev, err)
		}
		var version int
		if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != currentSchemaVersion {
			t.Fatal(version, err)
		}
		if err := db.RecoverOwners(ctx, func(string) bool { t.Fatal("unexpected probe"); return false }); err != nil {
			t.Fatal(err)
		}
	}
}
