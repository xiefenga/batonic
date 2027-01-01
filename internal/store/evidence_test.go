package store

import (
	"bytes"
	"database/sql"
	"errors"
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
		"17-repair_grants", "18-repair_grants", "19-ci-preview", "19-target_syncs", "20-main", "21-target_syncs", "21-ci-preview", "22-ci-preview", "23-ci-preview",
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
			setup := "DROP TABLE run_owners; DROP TABLE daemon_starts; DROP TABLE pending_gitlab_discussions; DROP TABLE review_submissions; DROP TRIGGER sync_progress; DROP TABLE target_syncs; DROP TABLE review_inputs; DROP TRIGGER reset_ci_detail;"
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
			switch preview {
			case "target_syncs":
				setup += syncSchema + "INSERT INTO target_syncs SELECT id,task_id,'source','target',1 FROM runs;"
			case "review_submissions":
				setup += submissionSchema + "INSERT INTO review_submissions SELECT id,16,1,0,1,1 FROM runs;"
			case "review_inputs":
				setup += "CREATE TABLE review_inputs(run_id INTEGER NOT NULL REFERENCES runs(id), digest TEXT NOT NULL, PRIMARY KEY(run_id,digest)) STRICT; INSERT INTO review_inputs SELECT id,'original' FROM runs;"
			case "repair_grants":
				setup += "DROP TABLE repair_offers; DROP TABLE paused_grant_runs; DROP TABLE repair_grants;"
				fallthrough
			case "run_owners":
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
			if preview == "repair_grants" {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				db = openStore(t, home)
				if reopened := read(); reopened.GrantStatus != (GrantStatus{}) || after.GrantStatus != (GrantStatus{}) {
					t.Fatal("run ID became authorization", reopened, after)
				}
				preview = "preview_repair_grants"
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
	if _, err := db.db.ExecContext(ctx, `DROP TABLE review_inputs; DROP TRIGGER expire_run_messages; DROP TRIGGER expire_task_messages; DROP TABLE task_messages; DROP TRIGGER reset_revision_status; DROP TABLE revision_status;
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

func TestReviewInputUpgrade(t *testing.T) {
	for _, tc := range []struct {
		version int
		layout  string
	}{
		{17, "discussion_only"}, {17, "revision_status"}, {17, "review_inputs"}, {17, "review_submissions"}, {17, "pending_gitlab_discussions"},
		{18, "resolved_submission"}, {18, "task_messages"}, {18, "review_inputs"}, {18, "pending_gitlab_discussions"},
		{19, "review_inputs"}, {19, "pending_gitlab_discussions"}, {20, "retry_requests"},
	} {
		t.Run(strconv.Itoa(tc.version)+"/"+tc.layout, func(t *testing.T) {
			layout := tc.layout
			messages := tc.version >= 19 || layout == "task_messages"
			revision := tc.version >= 18 || layout == "revision_status"
			discussionOnly := layout == "discussion_only"
			pending := layout == "pending_gitlab_discussions" || discussionOnly
			resolved := layout == "resolved_submission"
			submissions := layout == "review_submissions" || pending || resolved
			ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
			db := openStore(t, home)
			task := ok(db.BeginRun(ctx, trackedPR(t, db), "review", "codex", t.TempDir()))
			task = ok(db.SaveSession(ctx, task, "reviewer", nil))
			task, _, err := db.ReserveReviewTurn(ctx, task, "original")
			if err != nil {
				t.Fatal(err)
			}
			if err := db.ConfirmExit(ctx, task); err != nil {
				t.Fatal(err)
			}
			task = ok(db.EndRun(ctx, task, "", "review_missing"))
			if err := db.ObserveStatus(ctx, task, 16, platform.Revision{HeadSHA: task.HeadSHA, Conflict: true}, nil); err != nil {
				t.Fatal(err)
			}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec("DROP TABLE pending_gitlab_discussions; DROP TABLE review_submissions")
			if tc.version < 20 {
				exec(`DROP TRIGGER retire_request; DROP TABLE retry_requests;
 ALTER TABLE read_retries DROP COLUMN budget;
 ALTER TABLE read_retries DROP COLUMN worker;
 ALTER TABLE read_retries DROP COLUMN advanced;
 ALTER TABLE read_retries DROP COLUMN provider_until;
 ALTER TABLE fetch_failures DROP COLUMN provider_until;`)
			} else {
				exec("INSERT INTO retry_requests VALUES(?,?,'baseline',3)", task.ID, task.Version)
			}
			if !messages {
				exec("DROP TRIGGER expire_run_messages; DROP TRIGGER expire_task_messages; DROP TABLE task_messages")
			} else {
				exec("INSERT INTO task_messages VALUES('receipt',?,?,'binding',NULL,'delivered')", task.RunID, task.Version)
			}
			if !revision {
				exec("DROP TRIGGER reset_revision_status; DROP TABLE revision_status")
			}
			if layout != "review_inputs" {
				exec("DROP TABLE review_inputs")
			}
			if submissions {
				exec(`CREATE TABLE review_submissions (
 run_id INTEGER PRIMARY KEY REFERENCES runs(id),
 reviewer INTEGER NOT NULL CHECK(reviewer>0),
 attempt_turn INTEGER NOT NULL DEFAULT 0 CHECK(attempt_turn>=0),
 withdrawn INTEGER NOT NULL DEFAULT 0 CHECK(withdrawn IN (0,1)),
 possible INTEGER NOT NULL CHECK(possible IN (0,1)),
 retries INTEGER NOT NULL DEFAULT 0 CHECK(retries BETWEEN 0 AND 2)
 ) STRICT`)
				if !discussionOnly {
					exec("INSERT INTO review_submissions VALUES(?,16,1,0,?,1)", task.RunID, !resolved)
				}
			}
			if pending {
				exec("CREATE TABLE pending_gitlab_discussions (run_id INTEGER PRIMARY KEY REFERENCES runs(id)) STRICT")
				exec("INSERT INTO pending_gitlab_discussions VALUES(?)", task.RunID)
			}
			exec("PRAGMA user_version=" + strconv.Itoa(tc.version))
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for i := range 3 {
				rows, err := ReadStatus(ctx, home, false, 42)
				if err != nil || len(rows) != 1 || rows[0].Version != task.Version || (rows[0].Mergeability == "conflict") != revision {
					t.Fatal(rows, err)
				}
				if submissions {
					err = readSnapshot(ctx, home, func(tx *sql.Tx, _ int) error {
						var count int
						if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM review_submissions WHERE run_id=? AND reviewer=16 AND attempt_turn=1 AND possible=? AND retries=1", task.RunID, !resolved).Scan(&count); err != nil {
							return err
						}
						if (count == 0) != discussionOnly {
							t.Error("unexpected submission count", count)
						}
						if pending {
							if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM pending_gitlab_discussions WHERE run_id=?", task.RunID).Scan(&count); err != nil {
								return err
							}
							if count != 1 {
								t.Error("lost pending discussion")
							}
						}
						return nil
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				if i == 2 {
					break
				}
				db = openStore(t, home)
				var version int
				if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != currentSchemaVersion {
					t.Fatal(version, err)
				}
				seen, err := db.ReviewInputs(ctx, task)
				if err != nil || seen["original"] != (layout == "review_inputs") {
					t.Fatal(seen, err)
				}
				got, err := db.Task(ctx, task.ProjectID, task.Issue)
				if err != nil || got.Version != task.Version || (got.RetryStep == "baseline" && got.RetryLimit == 3) != (tc.version == 20) {
					t.Fatal(got, err)
				}
				if _, err := db.ReadRetry(ctx, Retry{ProjectID: task.ProjectID, Issue: task.Issue, TaskID: task.ID, Version: task.Version, Head: task.HeadSHA}); err != nil {
					t.Fatal(err)
				}
				var receipts int
				if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM task_messages WHERE run_id=? AND state='delivered'", task.RunID).Scan(&receipts); err != nil || (receipts == 1) != messages {
					t.Fatal(receipts, err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if submissions {
				db = openStore(t, home)
				baseline := ok(db.ContinueMissingReview(ctx, task, "original"))
				if baseline.Phase != "Blocked" || baseline.RunID != task.RunID {
					t.Fatal(baseline)
				}
				next, err := db.ContinueMissingReview(ctx, baseline, "original new")
				if resolved {
					if err != nil || next.RunID == task.RunID || next.Phase != "RunningReview" {
						t.Fatal(next, err)
					}
					next = ok(db.SaveSession(ctx, next, "reviewer", nil))
					if _, _, err = db.ReserveReviewTurn(ctx, next, "ordinary"); !errors.Is(err, ErrStale) {
						t.Fatal("ordinary prompt bypassed retry", err)
					}
					retry, _, err := db.StartSubmissionRetry(ctx, next, "original new", 16, 2, 10)
					if err != nil || retry.Turns != 1 || retry.RepairRounds != 0 {
						t.Fatal(retry, err)
					}
					sub, err := db.ReviewSubmission(ctx, retry, 16)
					if err != nil || sub.Retries != 2 || sub.Turns != 2 {
						t.Fatal(sub, err)
					}
					return
				}
				if !errors.Is(err, ErrStale) {
					t.Fatalf("continued with unresolved review write: %v", err)
				}
				late := ok(db.AcceptLateReview(ctx, baseline))
				if late.Phase != "Reviewing" || late.RunID != task.RunID || late.Turns != task.Turns {
					t.Fatal(late)
				}
			}
		})
	}
}

// Both previews extended v20 independently before review_inputs landed.
func TestReviewInputV21Previews(t *testing.T) {
	for _, tc := range []struct{ name, setup, verify string }{
		{"target_syncs", `
CREATE TABLE IF NOT EXISTS target_syncs (
 run_id INTEGER PRIMARY KEY REFERENCES runs(id),
 task_id INTEGER NOT NULL REFERENCES tasks(id),
 source TEXT NOT NULL COLLATE NOCASE,
 target TEXT NOT NULL COLLATE NOCASE,
 combined INTEGER NOT NULL CHECK(combined IN (0,1)),
 UNIQUE(task_id,source,target)
) STRICT;
CREATE TRIGGER IF NOT EXISTS sync_progress AFTER INSERT ON task_events
 WHEN new.fact='Repairing' AND EXISTS(
 SELECT 1 FROM runs WHERE task_id=new.task_id AND purpose='sync' AND ended_at IS NULL)
 BEGIN
 UPDATE task_events SET fact='Syncing' WHERE id=new.id;
 END;
PRAGMA user_version=21;
 INSERT INTO target_syncs SELECT id,task_id,'source','target',1 FROM runs WHERE role='Coder';`,
			`SELECT count(*) FROM target_syncs WHERE task_id=? AND source='source' AND target='target' AND combined=1`},
		{"ci_detail", `ALTER TABLE task_display ADD COLUMN ci_detail TEXT NOT NULL DEFAULT '';
 CREATE TRIGGER IF NOT EXISTS reset_ci_detail AFTER UPDATE OF head ON task_display
 WHEN new.head='' AND new.ci_detail<>'' BEGIN
 UPDATE task_display SET ci_detail='' WHERE task_id=new.task_id;
END;
PRAGMA user_version=21;
 UPDATE task_display SET ci_detail='check';`,
			`SELECT count(*) FROM task_display WHERE task_id=? AND ci_detail='check'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
			db := openStore(t, home)
			task := ok(db.BeginRun(ctx, trackedPR(t, db), "review", "codex", t.TempDir()))
			task = ok(db.SaveSession(ctx, task, "reviewer", nil))
			task = ok(db.StartTurn(ctx, task))
			if err := db.ConfirmExit(ctx, task); err != nil {
				t.Fatal(err)
			}
			task = ok(db.EndRun(ctx, task, "", "review_missing"))
			if err := db.ObserveStatus(ctx, task, 16, platform.Revision{HeadSHA: task.HeadSHA, Conflict: true}, &platform.CI{HeadSHA: task.HeadSHA, State: "failed"}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.db.ExecContext(ctx, "DROP TABLE review_inputs; DROP TRIGGER reset_ci_detail; ALTER TABLE task_display DROP COLUMN ci_detail;"+tc.setup); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for i := range 3 {
				if i > 0 {
					db = openStore(t, home)
					if i == 1 {
						task = ok(db.ContinueMissingReview(ctx, task, "original"))
					}
					seen, err := db.ReviewInputs(ctx, task)
					if err != nil || !seen["original"] || task.Phase != "Blocked" {
						t.Fatal(seen, err)
					}
					if err := db.Close(); err != nil {
						t.Fatal(err)
					}
				}
				rows, err := ReadStatus(ctx, home, false, 42)
				if err != nil || len(rows) != 1 || rows[0].Version != task.Version || rows[0].CIState != "failed" || rows[0].Mergeability != "conflict" {
					t.Fatal(rows, err)
				}
				err = readSnapshot(ctx, home, func(tx *sql.Tx, _ int) error {
					var count int
					if err := tx.QueryRowContext(ctx, tc.verify, task.ID).Scan(&count); err != nil {
						return err
					}
					if count != 1 {
						t.Error("lost preview evidence", count)
					}
					var installed bool
					if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='review_inputs')").Scan(&installed); err != nil {
						return err
					}
					if installed != (i > 0) {
						t.Error("unexpected review_inputs table state", installed)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
