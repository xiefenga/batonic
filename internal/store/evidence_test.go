package store

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

const dropEvidence = `DROP TRIGGER task_progress; DROP TRIGGER run_started; DROP TRIGGER run_ended; DROP TABLE task_events; DROP TABLE task_display;`

func TestStatusUpgradeAndObservations(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	s := openStore(t, home)
	task := trackedPR(t, s)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func() TaskStatus {
		t.Helper()
		d, err := ReadDashboard(ctx, home, task.Issue)
		check(err)
		if len(d.Tasks) != 1 || d.Tasks[0].Version != task.Version || d.Tasks[0].RepairRounds != 0 {
			t.Fatalf("unexpected task state %+v", d.Tasks)
		}
		return d.Tasks[0]
	}
	_, err := s.db.ExecContext(ctx, dropEvidence+"DROP TABLE task_settings; PRAGMA user_version=11")
	check(err)
	check(s.Close())
	if got := read(); got.Title != "" || got.Review != "" {
		t.Fatal(got)
	}
	s = openStore(t, home)
	for _, name := range []string{"One", "新しい\n題\u202e\x1b[2J", ""} {
		check(s.SaveTitle(ctx, task.ProjectID, task.Issue, name))
	}
	r := platform.Revision{HeadSHA: task.HeadSHA, Verdict: "APPROVED", ReviewObserved: true}
	ci := platform.CI{HeadSHA: task.HeadSHA, State: "pending", Detail: "Windows cancelled, optional, ignored", Passed: 5, Total: 7}
	observe := func() { check(s.ObserveStatus(ctx, task, 16, r, &ci)) }
	observe()
	first := read()
	if first.CIDetail != ci.Detail || first.Title != "新しい 題 [2J" || first.Review != "approved" || first.Total != 7 || first.Passed != 5 || first.CIState != "pending" {
		t.Fatal(first)
	}
	observe()
	check(s.Close())
	s = openStore(t, home)
	if got := read(); !reflect.DeepEqual(first, got) {
		t.Fatal(got)
	}
	r.Verdict = "CHANGES_REQUESTED"
	ci = platform.CI{HeadSHA: task.HeadSHA, State: "passed"}
	observe()
	if got := read(); got.CIDetail != "" || got.Review != "changes requested" || got.CIState != "passed" || len(got.Events) != 3 || got.Events[2].Fact != "CI passed" {
		t.Fatal(got)
	}
	r.Verdict = "DISMISSED"
	observe()
	if got := read(); got.Review != "dismissed" {
		t.Fatal(got)
	}
	r.Verdict = ""
	observe()
	if got := read(); got.Review != "pending" {
		t.Fatal(got)
	}
	r.Verdict = "APPROVED"
	check(s.ObserveStatus(ctx, task, 17, r, nil))
	if got := read(); got.Review != "" {
		t.Fatal(got)
	}
	r.HeadSHA = "stale"
	observe()
	if got := read(); got.Review != "" || got.Total != 0 || got.CIState != "" {
		t.Fatal(got)
	}
	old := task
	task = mustTask(t)(s.Transition(ctx, task, "Blocked", "head_changed", ""))
	r.HeadSHA = task.HeadSHA
	check(s.ObserveStatus(ctx, old, 16, r, &ci))
	if got := read(); got.Review != "" || got.Events[2].Fact != "Blocked" {
		t.Fatal(got)
	}
}

func TestTitleBound(t *testing.T) {
	prefix := strings.Repeat("a", 1023)
	if got := DisplayTitle(prefix + "e\u0301"); got != prefix {
		t.Fatal(len(got))
	}
}

func TestReadOnlyStatusBeforeEvidenceMigration(t *testing.T) {
	for _, version := range []int{11, 12} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			db := openStore(t, home)
			task := trackedPR(t, db)
			digest := ""
			if version == 12 {
				digest = strings.Repeat("a", 64)
				if _, err := db.db.ExecContext(ctx, "INSERT INTO task_settings(task_id,digest) VALUES(?,?)", task.ID, digest); err != nil {
					t.Fatal(err)
				}
			} else if _, err := db.db.ExecContext(ctx, "DROP TABLE task_settings"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.db.ExecContext(ctx, dropEvidence+"PRAGMA user_version="+strconv.Itoa(version)); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			snapshot := func() []byte {
				data, err := os.ReadFile(filepath.Join(home, "batonic.db"))
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			before := snapshot()
			for _, issue := range []int64{0, task.Issue} {
				rows, err := ReadStatus(ctx, home, true, issue)
				if err != nil || len(rows) != 1 || rows[0].ID != task.ID {
					t.Fatal(rows, err)
				}
				d, err := ReadDashboard(ctx, home, issue)
				if err != nil || len(d.Tasks) != 1 || d.Tasks[0].Version != task.Version {
					t.Fatal(d, err)
				}
			}
			if !bytes.Equal(before, snapshot()) {
				t.Fatal("status modified legacy database")
			}
			db = openStore(t, home)
			var schema int
			if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schema); err != nil || schema != currentSchemaVersion {
				t.Fatal(schema, err)
			}
			got, err := db.Task(ctx, task.ProjectID, task.Issue)
			if err != nil || got.SettingsDigest != digest || got.Version != task.Version {
				t.Fatal(got, err)
			}
			if err := db.SaveTitle(ctx, task.ProjectID, task.Issue, "Migrated"); err != nil {
				t.Fatal(err)
			}
			d, err := ReadDashboard(ctx, home, task.Issue)
			if err != nil || len(d.Tasks) != 1 || d.Tasks[0].Title != "Migrated" || len(d.Tasks[0].Events) != 2 {
				t.Fatal(d, err)
			}
		})
	}
}

func TestRecoverySupersedesDisplayedCI(t *testing.T) {
	for _, initial := range []string{"passed", "pending"} {
		t.Run(initial, func(t *testing.T) {
			ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
			db := openStore(t, home)
			task := trackedPR(t, db)
			task = ok(db.ObserveCI(ctx, task, initial))
			task = ok(db.BeginRun(ctx, task, "review", "codex", t.TempDir()))
			task = ok(db.SaveSession(ctx, task, "review-A", nil))
			task = ok(db.StartTurn(ctx, task))
			rev := platform.Revision{HeadSHA: task.HeadSHA, Verdict: "APPROVED"}
			ci := platform.CI{HeadSHA: task.HeadSHA, State: initial}
			if initial == "pending" {
				ci.Passed, ci.Total = 5, 7
			}
			if err := db.ObserveStatus(ctx, task, 16, rev, &ci); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = openStore(t, home)
			reconcile := func(o Observation) {
				r, err := db.Recovery(ctx, task)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.ObserveStatus(ctx, task, 16, rev, nil); err != nil {
					t.Fatal(err)
				}
				task = ok(db.Reconcile(ctx, task, r, o))
			}
			o := Observation{CI: "failed", Verdict: "APPROVED", IssueState: "open"}
			if initial == "pending" {
				pending := Observation{CI: "pending", Verdict: "APPROVED", IssueState: "open", Passed: 5, Total: 7}
				reconcile(pending)
				version := task.Version
				pending.Passed = 6
				reconcile(pending)
				rows, err := ReadStatus(ctx, home, false, task.Issue)
				if err != nil || len(rows) != 1 || rows[0].Passed != 6 || task.Version != version {
					t.Fatal(rows, err)
				}
			}
			reconcile(o)
			version := task.Version
			reconcile(o)
			if task.Version != version {
				t.Fatal("replayed recovery advanced task")
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = openStore(t, home)
			checkTask(t, db, task)
			rows, err := ReadStatus(ctx, home, false, task.Issue)
			if err != nil || len(rows) != 1 || rows[0].CIState != "failed" || rows[0].Passed != 0 || rows[0].Total != 0 || rows[0].Review != "approved" {
				t.Fatal(rows, err)
			}
			d, err := ReadDashboard(ctx, home, task.Issue)
			if err != nil || len(d.Tasks) != 1 || d.Tasks[0].CIState != "failed" {
				t.Fatal(d, err)
			}
			count := 0
			for _, e := range d.Tasks[0].Events {
				if e.Fact == "CI failed" {
					count++
				}
			}
			if count != 1 {
				t.Fatal(d.Tasks[0].Events)
			}
		})
	}
}

func TestRevisionEvidenceReplayAndReadErrors(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	db := openStore(t, home)
	task := trackedPR(t, db)
	r := platform.Revision{HeadSHA: task.HeadSHA, TargetSHA: "tip", ReviewObserved: true, Verdict: "CHANGES_REQUESTED", Conflict: true}
	ci := platform.CI{HeadSHA: task.HeadSHA, State: "failed"}
	save := func(rev platform.Revision, checks platform.CI) TaskStatus {
		t.Helper()
		if err := db.ObserveStatus(ctx, task, 16, rev, &checks); err != nil {
			t.Fatal(err)
		}
		rows, err := ReadStatus(ctx, home, false, task.Issue)
		if err != nil || len(rows) != 1 || rows[0].Version != task.Version || rows[0].RepairRounds != 0 {
			t.Fatal(rows, err)
		}
		return rows[0]
	}
	first := save(r, ci)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	if got := save(r, ci); !reflect.DeepEqual(first, got) {
		t.Fatal(first, got)
	}
	unknown := save(platform.Revision{}, platform.CI{})
	if unknown.Review != "changes requested" || unknown.CIState != "failed" || unknown.Mergeability != "conflict" || !unknown.CIUnknown || !unknown.ReviewUnknown || !unknown.MergeUnknown {
		t.Fatal(unknown)
	}
	clear := r
	clear.Verdict, clear.Conflict = "APPROVED", false
	passed := platform.CI{HeadSHA: task.HeadSHA, State: "passed"}
	if got := save(clear, passed); got.Review != "approved" || got.Mergeability != "clear" || got.CIState != "passed" {
		t.Fatal(got)
	}
	if got := save(platform.Revision{}, platform.CI{}); got.Review != "" || got.CIState != "" || got.Mergeability != "" {
		t.Fatal(got)
	}
	if got := save(r, ci); got.Review != first.Review || got.CIState != first.CIState || got.Mergeability != first.Mergeability || got.MergeUnknown {
		t.Fatal(got)
	}
	if got := save(platform.Revision{HeadSHA: task.HeadSHA, TargetSHA: "next", MergeUnknown: true}, platform.CI{}); got.Review != "" || got.CIState != "" || got.Mergeability != "" {
		t.Fatal(got)
	}
}

func TestCIDetailUpgrade(t *testing.T) {
	for _, layout := range []string{
		"16", "17-revision", "17-ci-preview", "17-task_messages", "18-task_messages", "18-ci-preview", "18-target_syncs",
		"18-run_owners", "17-review_inputs", "18-review_inputs", "17-review_submissions", "18-review_submissions",
		"17-repair_grants", "18-repair_grants", "19-ci-preview", "19-target_syncs", "20-main", "21-target_syncs",
	} {
		t.Run(layout, func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			db := openStore(t, home)
			task := trackedPR(t, db)
			r := platform.Revision{HeadSHA: task.HeadSHA, TargetSHA: "tip", Conflict: true, Verdict: "CHANGES_REQUESTED"}
			ci := platform.CI{HeadSHA: task.HeadSHA, State: "passed", Detail: "Windows cancelled, optional, ignored"}
			save := func() {
				t.Helper()
				if err := db.ObserveStatus(ctx, task, 16, r, &ci); err != nil {
					t.Fatal(err)
				}
			}
			save()
			setup := "DROP TRIGGER reset_ci_detail;"
			if layout[:2] < "20" {
				setup += "DROP TRIGGER retire_request; DROP TABLE retry_requests; ALTER TABLE read_retries DROP COLUMN worker; ALTER TABLE read_retries DROP COLUMN budget; ALTER TABLE read_retries DROP COLUMN advanced; ALTER TABLE read_retries DROP COLUMN provider_until; ALTER TABLE fetch_failures DROP COLUMN provider_until;"
			}
			hasRevision := layout == "17-revision" || layout[:2] >= "18"
			if !hasRevision {
				setup += "DROP TRIGGER reset_revision_status; DROP TABLE revision_status;"
			}
			hasDetail := strings.HasSuffix(layout, "-ci-preview")
			if !hasDetail {
				setup += "ALTER TABLE task_display DROP COLUMN ci_detail;"
			}
			_, preview, _ := strings.Cut(layout, "-")
			if preview == "revision" || preview == "ci-preview" || preview == "main" {
				preview = ""
			}
			if preview == "task_messages" || layout[:2] >= "19" {
				setup += "INSERT INTO task_messages SELECT 'known',id,5,'binding',x'1234','queued' FROM runs;"
			} else {
				setup += "DROP TRIGGER expire_run_messages; DROP TRIGGER expire_task_messages; DROP TABLE task_messages;"
			}
			if preview != "" && preview != "task_messages" {
				setup += "CREATE TABLE " + preview + " (run_id INTEGER REFERENCES runs(id)); INSERT INTO " + preview + " SELECT id FROM runs;"
			}
			if _, err := db.db.ExecContext(ctx, setup+"PRAGMA user_version="+layout[:2]); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			read := func() TaskStatus {
				t.Helper()
				rows, err := ReadStatus(ctx, home, false, task.Issue)
				if err != nil || len(rows) != 1 || rows[0].Review != "changes requested" || rows[0].CIState != "passed" || rows[0].Version != task.Version {
					t.Fatal(err, rows)
				}
				return rows[0]
			}
			before := read()
			db = openStore(t, home)
			after := read()
			if _, err := db.Task(ctx, task.ProjectID, task.Issue); err != nil {
				t.Fatal(err)
			}
			var version int
			if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != currentSchemaVersion {
				t.Fatal(version, err)
			}
			if preview != "" {
				var count int
				if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM "+preview+" WHERE run_id=?", task.RunID).Scan(&count); err != nil || count != 1 {
					t.Fatal(count, err)
				}
			}
			if hasRevision != (after.Mergeability == "conflict") || before.Mergeability != after.Mergeability || hasDetail != (after.CIDetail == ci.Detail) {
				t.Fatal(before, after)
			}
			save()
			ci.Detail = "Linux cancelled, optional, ignored"
			save()
			if got := read(); got.CIDetail != ci.Detail || got.Mergeability != "conflict" {
				t.Fatal(got)
			}
			newHead := strings.Repeat("f", 40)
			if _, err := db.db.ExecContext(ctx, "UPDATE tasks SET head_sha=? WHERE id=?", newHead, task.ID); err != nil {
				t.Fatal(err)
			}
			rows, err := ReadStatus(ctx, home, false, task.Issue)
			if err != nil || len(rows) != 1 || rows[0].HeadSHA != newHead || rows[0].CIDetail != "" || rows[0].Mergeability != "" || rows[0].Review != "" {
				t.Fatal(rows, err)
			}
			var detail string
			if err := db.db.QueryRowContext(ctx, "SELECT ci_detail FROM task_display WHERE task_id=?", task.ID).Scan(&detail); err != nil || detail != "" {
				t.Fatal(detail, err)
			}
		})
	}
}

func TestOptionalCIPreviewUpgrade(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	db := openStore(t, home)
	task := trackedPR(t, db)
	if err := db.ObserveStatus(ctx, task, 16, platform.Revision{HeadSHA: task.HeadSHA, Verdict: "CHANGES_REQUESTED"}, &platform.CI{HeadSHA: task.HeadSHA, State: "failed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `DROP TRIGGER reset_revision_status; DROP TABLE revision_status;
 DROP TRIGGER reset_ci_detail;
 UPDATE task_display SET ci_detail='check'; PRAGMA user_version=17;`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if i > 0 {
			db = openStore(t, home)
			var detail string
			if err := db.db.QueryRowContext(ctx, "SELECT ci_detail FROM task_display WHERE task_id=?", task.ID).Scan(&detail); err != nil || detail != "check" {
				t.Fatal(detail, err)
			}
			if err := db.ObserveStatus(ctx, task, 16, platform.Revision{HeadSHA: task.HeadSHA, Verdict: "CHANGES_REQUESTED", Conflict: true}, nil); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := ReadStatus(ctx, home, false, 42)
		if err != nil || len(rows) != 1 || rows[0].Review != "changes requested" || rows[0].CIState != "failed" || rows[0].Version != task.Version || (rows[0].Mergeability == "conflict") != (i > 0) {
			t.Fatal(rows, err)
		}
	}
}
