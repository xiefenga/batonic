package store

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestReadStatus(t *testing.T) {
	ctx, ok := t.Context(), mustTask(t)
	home := filepath.Join(t.TempDir(), "home #1 %")
	s := openStore(t, home)
	done := trackedPR(t, s)
	ok(s.Transition(ctx, done, "Done", "merged", "closed"))
	pending := claim(t, s, done.ProjectID, 1)
	blocked := claim(t, s, done.ProjectID, 2)
	ok(s.Finish(ctx, blocked, Outcome{Reason: "configuration"}))
	p := project(t.TempDir())
	p.Repository, p.RepositoryID = "z/other", 12
	id, err := s.Register(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	active := claim(t, s, id, 42)
	if _, err := s.db.ExecContext(ctx, `
 UPDATE tasks SET phase='Repairing',workspace='work',pull_request=8,ci_state='failed',repair_rounds=2 WHERE id=?1;
 INSERT INTO runs(task_id,writer,role,purpose,agent,baseline_sha,session_id,status,ended_at,started_at) VALUES
 (?1,'private','Coder','implementation','codex','a','old','verified',2,1),
 (?1,'private','Reviewer','review','pi','b','review-id','verified',3,2),
 (?1,'private','Coder','repair','codex','b','code-id','verified',4,3),
 (?1,'private','Coder','retry_repair','codex','c','','running',NULL,4)`, active.ID); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "batonic.db")
	read := func() []byte {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := read()
	tasks, err := ReadStatus(ctx, home, false, 0)
	if err != nil || len(tasks) != 3 {
		t.Fatalf("default: %+v %v", tasks, err)
	}
	r := tasks[0]
	if r.Repository != p.Repository || r.RunID != 5 || r.Role != "Coder" || r.Agent != "codex" ||
		!r.RetryRun || r.Status != "running" || r.StartedAt != 4 || r.PullRequest != 8 ||
		r.CIState != "failed" || r.RepairRounds != 2 || r.CoderSession != "" || r.Workspace != "" {
		t.Fatalf("running: %+v", r)
	}
	if tasks[1].Issue != pending.Issue || tasks[1].RunID != 0 || tasks[1].Phase != "Pending" || tasks[2].Reason != "configuration" {
		t.Fatalf("waiting: %+v", tasks)
	}
	tasks, err = ReadStatus(ctx, home, true, 0)
	if err != nil || len(tasks) != 4 || tasks[3].Phase != "Done" {
		t.Fatalf("all: %+v %v", tasks, err)
	}
	tasks, err = ReadStatus(ctx, home, false, 42)
	if err != nil || len(tasks) != 2 || tasks[0].CoderSession != "code-id" || tasks[0].ReviewerSession != "review-id" ||
		tasks[0].Workspace != "work" || tasks[1].CoderSession != "original" || tasks[1].Phase != "Done" {
		t.Fatalf("issue: %+v %v", tasks, err)
	}
	dashboard, err := ReadDashboard(ctx, home, 42)
	if err != nil || len(dashboard.Tasks) != 2 || len(dashboard.Projects) != 2 || len(dashboard.Runs) != 5 || dashboard.Runs[0].ID != 5 || dashboard.Runs[1].EndedAt != 4 || dashboard.Tasks[0].CoderSession != "code-id" {
		t.Fatalf("dashboard: %+v %v", dashboard, err)
	}
	current, err := s.Task(ctx, id, 42)
	if err != nil || current.ActivityID() == "" || current.ActivityID() != dashboard.Tasks[0].Activity || dashboard.Runs[0].TaskID != active.ID || dashboard.Tasks[0].ProjectID != id || dashboard.Tasks[1].Activity != "" {
		t.Fatal("activity projection", err)
	}
	if !bytes.Equal(before, read()) {
		t.Fatal("status changed database")
	}
	if _, err := s.db.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<101)
 INSERT INTO runs(task_id,writer,role,purpose,agent,baseline_sha,status,ended_at,started_at)
 SELECT ?1,'private','Coder','implementation','codex','a','verified',i+1,i FROM seq`, pending.ID); err != nil {
		t.Fatal(err)
	}
	history, err := ReadDashboard(ctx, home, 0)
	if err != nil || len(history.Runs) != 100 || history.Runs[0].ID != 106 || history.Runs[99].ID != 7 {
		t.Fatalf("recent history: %d %v", len(history.Runs), err)
	}
	filtered, err := ReadDashboard(ctx, home, 42)
	if err != nil || len(filtered.Runs) != 5 {
		t.Fatalf("filtered history: %d %v", len(filtered.Runs), err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE runs SET reason='authorization' WHERE id=5"); err != nil {
		t.Fatal(err)
	}
	revoked, err := ReadDashboard(ctx, home, 42)
	if err != nil || len(revoked.Tasks) != 2 || revoked.Tasks[0].Activity != "" {
		t.Fatal("revoked writer still eligible for activity", err)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version=2"); err != nil {
		t.Fatal(err)
	}
	before = read()
	if _, err := ReadStatus(ctx, home, true, 0); err == nil || !bytes.Equal(before, read()) {
		t.Fatal("status accepted or migrated old schema")
	}
}

func TestHistoryProjection(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	s := openStore(t, home)
	id := register(t, s)
	blocked := claim(t, s, id, 42)
	other := claim(t, s, id, 43)
	_, err := s.db.ExecContext(ctx, `
 UPDATE tasks SET phase='Blocked',reason='uncertain',workspace='secret',repair_rounds=1 WHERE id=?1;
 INSERT INTO runs(task_id,writer,role,purpose,agent,baseline_sha,session_id,status,ended_at,reason,turns) VALUES
 (?1,'secret','secret','secret','secret','secret','secret','blocked',5,'secret',0),
 (?1,'secret','Coder','retry_repair','secret','secret','secret','blocked',6,'uncertain',1);
 WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<101)
 INSERT INTO runs(task_id,writer,role,purpose,agent,baseline_sha,status,ended_at)
 SELECT ?2,'secret','Reviewer','retry_review','secret','secret','blocked',i FROM seq`, blocked.ID, other.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{-1, 0, 101} {
		if _, err := ReadHistory(ctx, home, 0, limit); err == nil {
			t.Fatal("accepted invalid limit", limit)
		}
	}
	all, err := ReadHistory(ctx, home, 0, 100)
	if err != nil || len(all) != 100 || all[0].ID != 103 || all[99].ID != 4 {
		t.Fatal("unbounded or unordered history", err)
	}
	rows, err := ReadHistory(ctx, home, 42, 2)
	if err != nil || len(rows) != 2 || rows[0].ID != 2 || rows[0].Purpose != "retry_repair" || rows[0].Rounds != 1 || rows[0].Turns != 1 || rows[0].Block != "uncertain" || rows[1].Purpose != "unknown" || rows[1].Role != "unknown" || rows[1].Reason != "unknown" {
		t.Fatalf("unexpected history %+v %v", rows, err)
	}
}

func TestActivityIDScope(t *testing.T) {
	id := activityID("writer-a", 183)
	if id == "" || id == activityID("writer-b", 183) || id == activityID("writer-a", 184) || activityID("", 183) != "" || activityID("writer-a", 0) != "" {
		t.Fatal("activity must identify one run and writer generation")
	}
}
