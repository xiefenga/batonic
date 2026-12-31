package store

import (
	"strings"
	"testing"
	"time"
)

func TestMigrateVersion14Retries(t *testing.T) {
	for _, layout := range []string{"publication", "retries"} {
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
			if layout == "retries" {
				drop = "DROP TABLE coding_issues; DROP TABLE publication_effects;"
				coding.IssueDigest = ""
				if err := db.SaveRetry(ctx, retry); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.db.ExecContext(ctx, drop+"PRAGMA user_version=14"); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = openStore(t, home)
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
			if layout == "publication" {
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
