package store

import (
	"errors"
	"reflect"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

func waitingWrite(task Task) platform.MergeWrite {
	return platform.MergeWrite{Method: "squash", Identity: platform.MergeIdentity{Host: "github.com", Repository: "org/repo", RepositoryID: 11, OwnerID: 10, CoderID: 13, ReviewerID: 16, MergerID: 21}, PullRequest: platform.PullRequest{Number: task.PullRequest, Branch: task.Branch, HeadSHA: task.HeadSHA, Target: task.Target}}
}

func TestWaitingMergeUpgrade(t *testing.T) {
	for _, version := range []string{"25", "26"} {
		t.Run(version, func(t *testing.T) { testWaitingMergeUpgrade(t, version) })
	}
}

func testWaitingMergeUpgrade(t *testing.T, version string) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := ok(db.Transition(ctx, trackedPR(t, db), "AwaitingMerge", "", ""))
	w := waitingWrite(task)
	if err := db.BindMerger(ctx, task.ProjectID, w.Identity, MergerBinding{BotID: w.Identity.MergerID, Generation: "test"}, ""); err != nil {
		t.Fatal(err)
	}
	task = ok(db.ReserveMerge(ctx, task, w.Identity, false))
	before, err := db.MergeIntent(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, "DROP TRIGGER expire_merger_generation; DROP TRIGGER invalidate_waiting_merge; DROP TABLE waiting_merges; ALTER TABLE merge_intents DROP COLUMN auto_revision; PRAGMA user_version="+version); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadStatus(ctx, home, true, task.Issue)
	if err != nil || len(snapshot) != 1 || snapshot[0].MergeState != "pending" {
		t.Fatal(snapshot, err)
	}
	db = openStore(t, home)
	upgraded, err := ReadStatus(ctx, home, true, task.Issue)
	if err != nil || !reflect.DeepEqual(snapshot, upgraded) {
		t.Fatal(upgraded, err)
	}
	after, err := db.MergeIntent(ctx, task.ID)
	if err != nil || before != after {
		t.Fatal(after, err)
	}
	if err = db.WaitForMerge(ctx, task, w, baseline, "test"); !errors.Is(err, ErrStale) {
		t.Fatal("accepted unresolved write", err)
	}
	if err = db.ObserveMerge(ctx, after, platform.MergeReceipt{Rejected: true}); err != nil {
		t.Fatal(err)
	}
	if err = db.WaitForMerge(ctx, task, w, baseline, "test"); err != nil {
		t.Fatal(err)
	}
	if err = db.WaitForMerge(ctx, task, w, baseline, "test"); !errors.Is(err, ErrStale) {
		t.Fatal("accepted replay", err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	got, err := db.WaitingMerges(ctx, task.ProjectID, task.Target)
	want := WaitingMerge{Generation: "test", TaskID: task.ID, Version: task.Version, Issue: task.Issue, TargetSHA: baseline, Write: w}
	if err != nil || len(got) != 1 || got[0] != want {
		t.Fatal(got, err)
	}
	ok(db.ReserveWaitingMerge(ctx, task, want))
	if got, err = db.WaitingMerges(ctx, task.ProjectID, task.Target); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	var integrity string
	var fk, v int
	if err = db.db.QueryRowContext(ctx, "SELECT (SELECT integrity_check FROM pragma_integrity_check), (SELECT count(*) FROM pragma_foreign_key_check), (SELECT user_version FROM pragma_user_version)").Scan(&integrity, &fk, &v); err != nil || integrity != "ok" || fk != 0 || v != currentSchemaVersion {
		t.Fatal(integrity, fk, v, err)
	}
}

func TestInvalidateWaitingMerge(t *testing.T) {
	for _, mode := range []string{"pause", "cancel", "retarget", "head", "revoked", "rotation"} {
		t.Run(mode, func(t *testing.T) {
			ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
			db := openStore(t, home)
			task := ok(db.Transition(ctx, trackedPR(t, db), "AwaitingMerge", "", ""))
			w := waitingWrite(task)
			if err := db.BindMerger(ctx, task.ProjectID, w.Identity, MergerBinding{BotID: w.Identity.MergerID, Generation: "test"}, ""); err != nil {
				t.Fatal(err)
			}
			if err := db.WaitForMerge(ctx, task, w, baseline, "test"); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "rotation":
				if err := db.BindMerger(ctx, task.ProjectID, w.Identity, MergerBinding{BotID: w.Identity.MergerID, Generation: "next"}, "test"); err != nil {
					t.Fatal(err)
				}
			case "pause", "cancel":
				ok(db.SetControls(ctx, task, mode == "pause", mode == "cancel"))
			case "revoked":
				ok(db.Transition(ctx, task, "Blocked", "authorization", ""))
			case "retarget", "head":
				if _, err := db.db.ExecContext(ctx, "UPDATE tasks SET target=?,head_sha=?,version=version+1 WHERE id=?", map[string]string{"retarget": "release", "head": task.Target}[mode], map[string]string{"retarget": task.HeadSHA, "head": baseline}[mode], task.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = openStore(t, home)
			for _, branch := range []string{task.Target, "release"} {
				if got, err := db.WaitingMerges(ctx, task.ProjectID, branch); err != nil || len(got) != 0 {
					t.Fatal(got, err)
				}
			}
			if err := db.WaitForMerge(ctx, task, w, baseline, "test"); !errors.Is(err, ErrStale) {
				t.Fatal("stale confirmation", err)
			}
		})
	}
}

// The earlier v21 queue preview predated task messages. Replaying the
// intervening migrations must preserve its original waiting request.
func TestWaitingMergePreview(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := ok(db.Transition(ctx, trackedPR(t, db), "AwaitingMerge", "", "open"))
	w := waitingWrite(task)
	if err := db.BindMerger(ctx, task.ProjectID, w.Identity, MergerBinding{BotID: w.Identity.MergerID, Generation: "test"}, ""); err != nil {
		t.Fatal(err)
	}
	w.Queue = true
	if err := db.WaitForMerge(ctx, task, w, baseline, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `DROP TRIGGER expire_run_messages; DROP TRIGGER expire_task_messages;
 DROP TABLE task_messages; PRAGMA user_version=21;`); err != nil {
		t.Fatal(err)
	}
	want := WaitingMerge{Generation: "test", TaskID: task.ID, Issue: task.Issue, Version: task.Version, Write: w, TargetSHA: baseline}
	for range 2 {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if rows, err := ReadStatus(ctx, home, true, task.Issue); err != nil || len(rows) != 1 || rows[0].Version != task.Version {
			t.Fatal(rows, err)
		}
		db = openStore(t, home)
		got, err := db.WaitingMerges(ctx, task.ProjectID, task.Target)
		if err != nil || len(got) != 1 || got[0] != want {
			t.Fatal(got, err)
		}
		var messages, version int
		if err = db.db.QueryRowContext(ctx, "SELECT count(*),(SELECT user_version FROM pragma_user_version) FROM task_messages").Scan(&messages, &version); err != nil || messages != 0 || version != currentSchemaVersion {
			t.Fatal(messages, version, err)
		}
	}
}

func TestWithdrawWaitingMerge(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := ok(db.Transition(ctx, trackedPR(t, db), "AwaitingMerge", "", "open"))
	w := waitingWrite(task)
	if err := db.BindMerger(ctx, task.ProjectID, w.Identity, MergerBinding{BotID: w.Identity.MergerID, Generation: "test"}, ""); err != nil {
		t.Fatal(err)
	}
	enqueue := func(task Task) WaitingMerge {
		t.Helper()
		if err := db.WaitForMerge(ctx, task, w, baseline, "test"); err != nil {
			t.Fatal(err)
		}
		rows, err := db.WaitingMerges(ctx, task.ProjectID, task.Target)
		if err != nil || len(rows) != 1 {
			t.Fatal(rows, err)
		}
		return rows[0]
	}
	first := enqueue(task)
	stale := func(_ Task, err error) {
		t.Helper()
		if !errors.Is(err, ErrStale) {
			t.Fatal("accepted stale operation", err)
		}
	}
	stale(db.ReserveMerge(ctx, task, w.Identity, false))
	for _, alter := range []func(*WaitingMerge){
		func(m *WaitingMerge) { m.Write.Method = "merge" },
		func(m *WaitingMerge) { m.Write.Queue = true },
		func(m *WaitingMerge) { m.Write.Identity.MergerID++ },
		func(m *WaitingMerge) { m.TargetSHA = head },
		func(m *WaitingMerge) { m.Write.PullRequest.HeadSHA = baseline },
	} {
		wrong := first
		alter(&wrong)
		stale(db.WithdrawWaitingMerge(ctx, task, wrong))
		stale(db.ReserveWaitingMerge(ctx, task, wrong))
	}
	next := ok(db.WithdrawWaitingMerge(ctx, task, first))
	if next.Version != task.Version+1 || next.Phase != task.Phase {
		t.Fatal(next)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	if rows, err := db.WaitingMerges(ctx, task.ProjectID, task.Target); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	stale(db.ReserveWaitingMerge(ctx, task, first))
	if err := db.WaitForMerge(ctx, task, w, baseline, "test"); !errors.Is(err, ErrStale) {
		t.Fatal("replayed withdrawn request", err)
	}
	w.Method = "merge"
	replacement := enqueue(next)
	stale(db.WithdrawWaitingMerge(ctx, next, first))
	stale(db.ReserveWaitingMerge(ctx, next, first))
	submitted := ok(db.ReserveWaitingMerge(ctx, next, replacement))
	stale(db.WithdrawWaitingMerge(ctx, submitted, replacement))
	if intents, err := db.UnresolvedMerges(ctx, task.ProjectID, task.Target); err != nil || len(intents) != 1 || intents[0].Method != "merge" {
		t.Fatal(intents, err)
	}
}

func TestOriginalMergeTargetAfterRestart(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := ok(db.Transition(ctx, trackedPR(t, db), "AwaitingMerge", "", "open"))
	w := waitingWrite(task)
	if err := db.BindMerger(ctx, task.ProjectID, w.Identity, MergerBinding{BotID: w.Identity.MergerID, Generation: "test"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.WaitForMerge(ctx, task, w, baseline, "test"); err != nil {
		t.Fatal(err)
	}
	check := func(want ...string) {
		t.Helper()
		got, err := db.MergeTargets(ctx, task.ProjectID)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal(got, err)
		}
	}
	check("main")
	req, err := db.WaitingMerges(ctx, task.ProjectID, "main")
	if err != nil || len(req) != 1 {
		t.Fatal(req, err)
	}
	ok(db.ReserveWaitingMerge(ctx, task, req[0]))
	if _, err = db.db.ExecContext(ctx, "UPDATE tasks SET target='release',version=version+1,paused=1 WHERE id=?", task.ID); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	check("main")
	original, err := db.MergeIntent(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.RetireMerge(ctx, original); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestWaitingMergeUnboundPreview(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := ok(db.Transition(ctx, trackedPR(t, db), "AwaitingMerge", "", ""))
	w := waitingWrite(task)
	if err := db.BindMerger(ctx, task.ProjectID, w.Identity, MergerBinding{BotID: w.Identity.MergerID, Generation: "test"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.WaitForMerge(ctx, task, w, baseline, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, "DROP TRIGGER expire_merger_generation; ALTER TABLE waiting_merges DROP COLUMN generation; PRAGMA user_version=22"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	if rows, err := db.WaitingMerges(ctx, task.ProjectID, task.Target); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if err := db.WaitForMerge(ctx, task, w, baseline, "test"); !errors.Is(err, ErrStale) {
		t.Fatal("unbound replay", err)
	}
}

func TestWaitingMergeConsent(t *testing.T) {
	for _, revision := range []int64{0, 7} {
		ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
		db := openStore(t, home)
		task := ok(db.Transition(ctx, trackedPR(t, db), "AwaitingMerge", "", ""))
		w := waitingWrite(task)
		if err := db.BindMerger(ctx, task.ProjectID, w.Identity, MergerBinding{BotID: w.Identity.MergerID, Generation: "test"}, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.ExecContext(ctx, "INSERT INTO enabled_projects VALUES(?)", task.ProjectID); err != nil {
			t.Fatal(err)
		}
		for i := int64(0); i < revision; i++ {
			if err := db.SetAutoMergeConsent(ctx, task, i, w.Method, i%2 == 0); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.WaitForAutomaticMerge(ctx, task, w, baseline, "test", revision); err != nil {
			t.Fatal(err)
		}
		rows, err := db.WaitingMerges(ctx, task.ProjectID, task.Target)
		if err != nil || len(rows) != 1 || !rows[0].Automatic || rows[0].ConsentRevision != revision {
			t.Fatal(rows, err)
		}
		stale := rows[0]
		stale.Automatic = false
		stale.ConsentRevision = 0
		if _, err = db.ReserveWaitingMerge(ctx, task, stale); !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
		stale = rows[0]
		stale.ConsentRevision++
		if _, err = db.ReserveWaitingMerge(ctx, task, stale); !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
		ok(db.ReserveWaitingMerge(ctx, task, rows[0]))
		if err = db.Close(); err != nil {
			t.Fatal(err)
		}
		db = openStore(t, home)
		intent, err := db.MergeIntent(ctx, task.ID)
		if err != nil || !intent.Automatic || intent.ConsentRevision != revision {
			t.Fatal(intent, err)
		}
		intent.Automatic = false
		intent.ConsentRevision = 0
		if err = db.ObserveMerge(ctx, intent, platform.MergeReceipt{Rejected: true}); !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
	}
}
