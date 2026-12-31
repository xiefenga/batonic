package store

import (
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
)

func TestMigrateReadRetries(t *testing.T) {
	for _, layout := range []string{"14", "14-preview", "15", "15-preview"} {
		t.Run(layout, func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			db := openStore(t, home)
			projectID := register(t, db)
			pending := claim(t, db, projectID, 42)
			coding := claim(t, db, projectID, 43)
			coding.IssueDigest = strings.Repeat("a", 64)
			ok := mustTask(t)
			coding = ok(db.Begin(ctx, coding, "codex", t.TempDir(), baseline, "main"))
			coding = ok(db.SaveSession(ctx, coding, "session", nil))
			coding = ok(db.StartTurn(ctx, coding))
			coding = ok(db.Finish(ctx, coding, Outcome{Reason: "ambiguous"}))
			retry := Retry{ProjectID: projectID, Issue: pending.Issue, TaskID: pending.ID, Version: pending.Version, Stage: "dependencies", Reason: "temporary", Attempt: 1, Due: time.Unix(1700000000, 123)}
			drop := "DROP TRIGGER invalidate_read_retry; DROP TABLE read_retries;"
			preview := strings.HasSuffix(layout, "-preview")
			if preview {
				drop = ""
				if layout == "14-preview" {
					drop = "DROP TABLE coding_issues; DROP TABLE publication_effects;"
					coding.IssueDigest = ""
				}
				if err := db.SaveRetry(ctx, retry); err != nil {
					t.Fatal(err)
				}
			}
			if layout == "15" {
				drop += "ALTER TABLE fetch_failures DROP COLUMN provider_until;"
				fetch := ok(db.Begin(ctx, claim(t, db, projectID, 44), "codex", t.TempDir(), baseline, "main"))
				ok(db.Finish(ctx, fetch, Outcome{Reason: StartupFetch, FetchCategory: "transport", FetchDue: 9000}))
			} else {
				drop += "DROP TABLE fetch_failures;"
			}
			if _, err := db.db.ExecContext(ctx, drop+"PRAGMA user_version="+strings.TrimSuffix(layout, "-preview")); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			status, err := ReadStatus(ctx, home, true, 43)
			if err != nil || len(status) != 1 {
				t.Fatal(status, err)
			}
			if layout == "15" {
				rows, err := ReadStatus(ctx, home, true, 44)
				if err != nil || len(rows) != 1 || rows[0].FetchProviderUntil != 9000*int64(time.Millisecond) {
					t.Fatal(rows, err)
				}
			}
			db = openStore(t, home)
			if layout == "15" {
				if fetch := ok(db.Task(ctx, projectID, 44)); fetch.FetchDue != 9000 || fetch.FetchProviderUntil != 9000*int64(time.Millisecond) {
					t.Fatal(fetch)
				}
			}
			var version int
			if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != currentSchemaVersion {
				t.Fatal(version, err)
			}
			got := ok(db.Task(ctx, projectID, coding.Issue))
			if got.IssueDigest != coding.IssueDigest || got.Version != coding.Version {
				t.Fatal(got)
			}
			var effects int
			if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM publication_effects WHERE run_id=?", coding.RunID).Scan(&effects); err != nil || effects != 1 {
				t.Fatal(effects, err)
			}
			if !preview {
				if err := db.SaveRetry(ctx, retry); err != nil {
					t.Fatal(err)
				}
			}
			if saved, err := db.ReadRetry(ctx, retry); err != nil || saved != retry {
				t.Fatal(saved, err)
			}
			ok(db.SetControls(ctx, pending, true, false))
			if saved, err := db.ReadRetry(ctx, retry); err != nil || saved != (Retry{}) {
				t.Fatal(saved, err)
			}
		})
	}
}

func TestMigrateWorkerSchedule(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	db := openStore(t, home)
	task := claim(t, db, register(t, db), 42)
	_, err := db.db.ExecContext(ctx, `DROP TRIGGER retire_request; DROP TABLE retry_requests;
 DROP TRIGGER invalidate_read_retry; DROP TABLE read_retries;`+retrySchema)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.db.ExecContext(ctx, `INSERT INTO read_retries VALUES(?,?,?,?,'','baseline','temporary',1,9000)`, task.ProjectID, task.Issue, task.ID, task.Version)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	r, err := db.ReadRetry(ctx, Retry{ProjectID: task.ProjectID, Issue: 42, TaskID: task.ID, Version: task.Version})
	if err != nil || r.Attempt != 1 || !r.Worker || r.Advanced || r.ProviderUntil != 9000 || r.Due.UnixNano() != 9000 {
		t.Fatal(r, err)
	}
}

func TestRetryRevisionUpgrade(t *testing.T) {
	for _, layout := range []string{"main17", "main18", "retry17", "retry18", "retry19"} {
		t.Run(layout, func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			db := openStore(t, home)
			task := trackedPR(t, db)
			if err := db.ObserveStatus(ctx, task, 16, platform.Revision{HeadSHA: task.HeadSHA, ReviewObserved: true, Verdict: "CHANGES_REQUESTED"}, &platform.CI{HeadSHA: task.HeadSHA, State: "failed"}); err != nil {
				t.Fatal(err)
			}
			retry := strings.HasPrefix(layout, "retry")
			schedule := retry && layout != "retry17"
			var setup string
			if layout == "main18" {
				setup = `INSERT INTO task_messages SELECT 'msg',id,1,'binding',x'010203','queued' FROM runs LIMIT 1;`
			} else {
				setup = "DROP TRIGGER expire_run_messages; DROP TRIGGER expire_task_messages; DROP TABLE task_messages;"
			}
			if layout == "retry17" || layout == "retry18" {
				setup += "DROP TRIGGER reset_revision_status; DROP TABLE revision_status;"
			}
			if !retry {
				setup += `DROP TRIGGER retire_request; DROP TABLE retry_requests;
 ALTER TABLE read_retries DROP COLUMN budget;
 ALTER TABLE read_retries DROP COLUMN worker;
 ALTER TABLE read_retries DROP COLUMN advanced;`
			} else {
				setup += `INSERT INTO retry_requests SELECT id,version,'baseline',3 FROM tasks;`
			}
			if schedule {
				setup += `INSERT INTO read_retries SELECT project_id,issue,id,version,head_sha,'baseline','temporary',2,500,3,1,1,450 FROM tasks;`
			} else {
				setup += `ALTER TABLE read_retries DROP COLUMN provider_until;
 ALTER TABLE fetch_failures DROP COLUMN provider_until;`
			}
			setup += "PRAGMA user_version=" + layout[len(layout)-2:]
			if _, err := db.db.ExecContext(ctx, setup); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				rows, err := ReadStatus(ctx, home, false, 42)
				if err != nil || len(rows) != 1 || rows[0].Version != task.Version || rows[0].Review != "changes requested" || rows[0].CIState != "failed" {
					t.Fatal(rows, err)
				}
				db = openStore(t, home)
				var messages int
				if err := db.db.QueryRowContext(ctx, `SELECT count(*) FROM task_messages WHERE id='msg' AND state='queued' AND body=x'010203'`).Scan(&messages); err != nil || (messages == 1) != (layout == "main18") {
					t.Fatal(messages, err)
				}
				got, err := db.Task(ctx, task.ProjectID, 42)
				if err != nil || got.Version != task.Version || retry && (got.RetryStep != "baseline" || got.RetryLimit != 3) {
					t.Fatal(got, err)
				}
				saved, err := db.ReadRetry(ctx, Retry{ProjectID: task.ProjectID, Issue: 42, TaskID: task.ID, Version: task.Version, Head: task.HeadSHA})
				if err != nil || schedule && (saved.Stage != "baseline" || saved.Attempt != 2 || saved.Limit != 3 || !saved.Worker || !saved.Advanced || saved.Due.UnixNano() != 500 || saved.ProviderUntil != 450) {
					t.Fatal(saved, err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
