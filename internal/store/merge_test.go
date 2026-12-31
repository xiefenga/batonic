package store

import (
	"errors"
	"reflect"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

func TestMergeReservation(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	pr := trackedPR(t, db)
	id := platform.MergeIdentity{Host: "github.com", Repository: "org/repo", RepositoryID: 11, OwnerID: 10, CoderID: 13, ReviewerID: 16, MergerID: 21}
	current := ok(db.Transition(ctx, pr, "AwaitingMerge", "", ""))
	reserved := ok(db.ReserveMerge(ctx, current, id, true))
	for _, task := range []Task{current, reserved} {
		if _, err := db.ReserveMerge(ctx, task, id, false); !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
	}
	if _, err := db.BeginRun(ctx, reserved, "repair", "codex", reserved.Workspace); err == nil {
		t.Fatal("started writer during submission")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	m, err := db.MergeIntent(ctx, reserved.ID)
	if err != nil || m.State != "pending" || !m.Queue || m.Head != head || m.Version != reserved.Version {
		t.Fatal(m, err)
	}
	if err = db.ObserveMerge(ctx, m, platform.MergeReceipt{ID: "123", Queued: true}); err != nil {
		t.Fatal(err)
	}
	if err = db.ObserveMerge(ctx, m, platform.MergeReceipt{ID: "123", Rejected: true}); !errors.Is(err, ErrStale) {
		t.Fatal("late result overwrote queue", err)
	}
	m, err = db.MergeIntent(ctx, reserved.ID)
	if err != nil || m.State != "queued" {
		t.Fatal(m, err)
	}
	if err = db.ObserveMerge(ctx, m, platform.MergeReceipt{ID: "123", Rejected: true}); err != nil {
		t.Fatal(err)
	}
	next := ok(db.ReserveMerge(ctx, reserved, id, true))
	if err = db.ObserveMerge(ctx, m, platform.MergeReceipt{ID: "123", Rejected: true}); !errors.Is(err, ErrStale) {
		t.Fatal("stale result overwrote new intent", err)
	}
	if next.Phase != "AwaitingMerge" {
		t.Fatal(next.Phase)
	}
}

func TestRetireOriginalMerge(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := trackedPR(t, db)
	task = ok(db.Transition(ctx, task, "AwaitingMerge", "", ""))
	id := platform.MergeIdentity{Host: "github.com", Repository: "org/repo", RepositoryID: 11, OwnerID: 10, CoderID: 13, ReviewerID: 16, MergerID: 21}
	task = ok(db.ReserveMerge(ctx, task, id, true))
	m, err := db.MergeIntent(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.db.ExecContext(ctx, "UPDATE tasks SET target='release',head_sha=?,version=version+1,paused=1 WHERE id=?", baseline, task.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := ReadStatus(ctx, home, true, task.Issue)
	if err != nil || len(rows) != 1 || rows[0].MergeState != "pending" {
		t.Fatal(rows, err)
	}
	bad := m
	bad.Target = "release"
	if err = db.RetireMerge(ctx, bad); !errors.Is(err, ErrStale) {
		t.Fatal("retired another target")
	}
	if err = db.RetireMerge(ctx, m); err != nil {
		t.Fatal(err)
	}
	after := ok(db.Task(ctx, task.ProjectID, task.Issue))
	if !after.Paused || after.Version != task.Version+1 || after.Target != "release" || after.HeadSHA != baseline || after.Phase == "Done" {
		t.Fatal(after)
	}
	rows, err = ReadStatus(ctx, home, true, task.Issue)
	if err != nil || len(rows) != 1 || rows[0].MergeState != "" {
		t.Fatal(rows, err)
	}
}

func TestMergeUpgrade(t *testing.T) {
	for _, version := range []string{"24", "25"} {
		t.Run(version, func(t *testing.T) { testMergeUpgrade(t, version) })
	}
}

func testMergeUpgrade(t *testing.T, source string) {
	ctx, home := t.Context(), t.TempDir()
	db := openStore(t, home)
	task := trackedPR(t, db)
	rev := platform.Revision{HeadSHA: task.HeadSHA, TargetSHA: baseline, Conflict: true, Verdict: "CHANGES_REQUESTED"}
	ci := platform.CI{HeadSHA: task.HeadSHA, State: "passed", Detail: "optional check ignored"}
	if err := db.ObserveStatus(ctx, task, 16, rev, &ci); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, "INSERT INTO task_messages VALUES('fixture',?,?,'binding',X'0123FF','queued')", task.RunID, task.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, "INSERT INTO retry_requests VALUES(?,?,'review',3)", task.ID, task.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, "INSERT INTO read_retries(project_id,issue,task_id,version,head,stage,reason,attempt,due,provider_until) VALUES(?,?,?,?,?,'ci','rate_limit',1,9000,8500)", task.ProjectID, task.Issue, task.ID, task.Version, task.HeadSHA); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"INSERT INTO review_inputs VALUES(?, 'digest')",
		"INSERT INTO target_syncs SELECT ?,id,head_sha,target,1 FROM tasks WHERE issue=42",
		"INSERT INTO review_submissions VALUES(?,16,1,0,1,1)",
		"INSERT INTO pending_gitlab_discussions VALUES(?)",
	} {
		if _, err := db.db.ExecContext(ctx, query, task.RunID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.db.ExecContext(ctx, "DROP TRIGGER guard_merge; DROP TABLE merge_intents; DROP TABLE merger_bindings; PRAGMA user_version="+source); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := ReadStatus(ctx, home, true, task.Issue)
	if err != nil || len(before) != 1 || before[0].Mergeability != "conflict" || before[0].Review != "changes requested" || before[0].CIDetail != ci.Detail {
		t.Fatal(before, err)
	}
	db = openStore(t, home)
	after, err := ReadStatus(ctx, home, true, task.Issue)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal(after, err)
	}
	var objects int
	if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name IN ('guard_merge','merger_bindings','merge_intents')").Scan(&objects); err != nil || objects != 3 {
		t.Fatal(objects, err)
	}
	var retained bool
	if err := db.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_messages WHERE id='fixture' AND body=X'0123FF' AND state='queued')
 AND EXISTS(SELECT 1 FROM retry_requests WHERE task_id=? AND version=? AND step='review' AND budget=3)
 AND EXISTS(SELECT 1 FROM review_inputs WHERE digest='digest')
 AND EXISTS(SELECT 1 FROM target_syncs WHERE combined=1)
 AND EXISTS(SELECT 1 FROM review_submissions WHERE reviewer=16 AND possible=1 AND retries=1)
 AND EXISTS(SELECT 1 FROM pending_gitlab_discussions)
 AND EXISTS(SELECT 1 FROM read_retries WHERE task_id=? AND provider_until=8500 AND due=9000)`, task.ID, task.Version, task.ID).Scan(&retained); err != nil || !retained {
		t.Fatal("lost pre-upgrade state", err)
	}
	var integrity string
	var fk, version int
	if err = db.db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatal(integrity, err)
	}
	if err = db.db.QueryRowContext(ctx, "SELECT count(*) FROM pragma_foreign_key_check").Scan(&fk); err != nil || fk != 0 {
		t.Fatal(fk, err)
	}
	if err = db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != currentSchemaVersion {
		t.Fatal(version, err)
	}
	if rows, err := db.UnresolvedMerges(ctx, task.ProjectID, task.Target); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
}

func TestMergerRotation(t *testing.T) {
	ctx, ok := t.Context(), mustTask(t)
	db := openStore(t, t.TempDir())
	pr := trackedPR(t, db)
	id := platform.MergeIdentity{Host: "github.com", Repository: "org/repo", RepositoryID: 11, OwnerID: 10, CoderID: 13, ReviewerID: 16, MergerID: 21}
	b := MergerBinding{BotID: 21, AppID: 22, InstallationID: 23, Generation: "one"}
	if err := db.BindMerger(ctx, pr.ProjectID, id, b, ""); err != nil {
		t.Fatal(err)
	}
	current := ok(db.Transition(ctx, pr, "AwaitingMerge", "", ""))
	_ = ok(db.ReserveMerge(ctx, current, id, true))
	b.Generation = "two"
	if err := db.BindMerger(ctx, pr.ProjectID, id, b, ""); !errors.Is(err, ErrStale) {
		t.Fatal("stale rotation", err)
	}
	if err := db.BindMerger(ctx, pr.ProjectID, id, b, "one"); err != nil {
		t.Fatal(err)
	}
	if got, err := db.Merger(ctx, pr.ProjectID); err != nil || got != b {
		t.Fatal(got, err)
	}
	id.MergerID, b.BotID, b.Generation = 33, 33, "three"
	if err := db.BindMerger(ctx, pr.ProjectID, id, b, "two"); !errors.Is(err, ErrStale) {
		t.Fatal("replaced active actor", err)
	}
}
