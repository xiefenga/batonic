package store

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	baseline = "aaaaaaaabbbbbbbbccccccccddddddddeeeeeeee"
	head     = "1111111122222222333333334444444455555555"
)

func register(t *testing.T, s *Store) int64 {
	t.Helper()
	id, err := s.Register(t.Context(), project(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func claim(t *testing.T, s *Store, projectID, issue int64) Task {
	t.Helper()
	task, created, err := s.Claim(t.Context(), projectID, issue)
	if err != nil || !created || !task.Pending || task.Phase != "Pending" || task.Version != 1 || task.CoderID != 13 {
		t.Fatalf("claim %+v, created=%t err=%v", task, created, err)
	}
	return task
}

func checkTask(t *testing.T, s *Store, want Task) {
	t.Helper()
	got, created, err := s.Claim(t.Context(), want.ProjectID, want.Issue)
	if err != nil || created || !reflect.DeepEqual(got, want) {
		t.Fatalf("replay returned %+v, created=%t err=%v, want %+v", got, created, err, want)
	}
}

func TestConcurrentClaimsAndWriters(t *testing.T) {
	home := t.TempDir()
	ctx := t.Context()
	stores := make([]*Store, 10)
	for i := range stores {
		stores[i] = openStore(t, home)
	}
	projectID := register(t, stores[0])
	if _, _, err := stores[0].Claim(ctx, projectID+1, 42); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing registration: %v", err)
	}

	type result struct {
		task    Task
		created bool
		err     error
	}
	results := make(chan result, len(stores))
	for _, s := range stores {
		go func() {
			task, created, err := s.Claim(ctx, projectID, 42)
			results <- result{task, created, err}
		}()
	}
	var first Task
	var created int
	for range stores {
		r := <-results
		if r.err != nil || !r.task.Pending || r.task.Version != 1 || first.ID != 0 && first.ID != r.task.ID {
			t.Fatalf("duplicate or failed claim %+v", r)
		}
		if r.created {
			created++
		}
		first = r.task
	}
	if created != 1 {
		t.Fatalf("created %d times", created)
	}
	var count int
	if err := stores[0].db.QueryRowContext(ctx, "SELECT count(*) FROM pending_actions").Scan(&count); err != nil || count != 1 {
		t.Fatalf("actions=%d err=%v", count, err)
	}

	workspace := t.TempDir()
	for _, s := range stores {
		go func() {
			task, err := s.Begin(ctx, first, "codex", workspace, baseline, "main")
			results <- result{task: task, err: err}
		}()
	}
	var winners int
	for range stores {
		r := <-results
		if errors.Is(r.err, ErrStale) {
			continue
		}
		if r.err != nil || r.task.Pending || r.task.RunID <= 0 || r.task.Version != 2 {
			t.Fatalf("bad run result %+v", r)
		}
		winners++
	}
	if winners != 1 {
		t.Fatalf("started %d writers", winners)
	}

	other := project(t.TempDir())
	other.Repository, other.RepositoryID = "org/second", 12
	secondID, err := stores[0].Register(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if claim(t, stores[0], secondID, 42).ID == first.ID {
		t.Fatal("cross-project collision")
	}
}

func TestVersionedRun(t *testing.T) {
	home := t.TempDir()
	s := openStore(t, home)
	ctx := t.Context()
	task := claim(t, s, register(t, s), 42)
	path := t.TempDir()
	run, err := s.Begin(ctx, task, "codex", path, baseline, "main")
	if err != nil || run.Pending || run.Phase != "Coding" || run.Workspace != path || run.Target != "main" || run.BaselineSHA != baseline || run.Agent != "codex" {
		t.Fatalf("run %+v err=%v", run, err)
	}
	if _, err := s.StartTurn(ctx, run); !errors.Is(err, ErrStale) {
		t.Fatal("dispatched before session")
	}
	session, err := s.SaveSession(ctx, run, "opaque / session-A", map[string]string{"mode": "read-only"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveSession(ctx, session, "session-B", nil); !errors.Is(err, ErrStale) {
		t.Fatal("replaced session")
	}
	observer := openStore(t, home)
	checkTask(t, observer, session)
	if _, err := observer.StartTurn(ctx, session); !errors.Is(err, ErrStale) {
		t.Fatal("run hijacked")
	}
	turn, err := s.StartTurn(ctx, session)
	if err != nil || turn.Turns != 1 || turn.Version != 4 {
		t.Fatalf("turn %+v err=%v", turn, err)
	}
	if _, err := s.StartTurn(ctx, session); !errors.Is(err, ErrStale) {
		t.Fatal("duplicate turn")
	}
	last, err := s.StartTurn(ctx, turn)
	if err != nil || last.Turns != 2 {
		t.Fatal("missing continuation")
	}
	result := Outcome{PullRequest: 7, Branch: "feature/task", HeadSHA: head}
	if _, err := s.Finish(ctx, turn, result); !errors.Is(err, ErrStale) {
		t.Fatal("accepted stale writer")
	}
	finished, err := s.Finish(ctx, last, result)
	if err != nil || finished.Phase != "Reviewing" || finished.Version != 6 || finished.PullRequest != 7 || finished.Branch != "feature/task" || finished.HeadSHA != head {
		t.Fatalf("finish %+v err=%v", finished, err)
	}
	if _, err := s.Finish(ctx, finished, result); !errors.Is(err, ErrStale) {
		t.Fatal("finished twice")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	checkTask(t, openStore(t, home), finished)
	var status, sha string
	var pr, ended int64
	err = observer.db.QueryRowContext(ctx, "SELECT status,head_sha,pull_request,ended_at FROM runs WHERE id=?", finished.RunID).Scan(&status, &sha, &pr, &ended)
	if err != nil || status != "verified" || sha != head || pr != 7 || ended == 0 {
		t.Fatal("run and task diverged")
	}
}

func TestControlsAndRestart(t *testing.T) {
	home := t.TempDir()
	s := openStore(t, home)
	ctx := t.Context()
	task := claim(t, s, register(t, s), 1)
	paused, err := s.SetControls(ctx, task, true, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range []Task{task, paused} {
		if _, err := s.Begin(ctx, snapshot, "codex", t.TempDir(), baseline, "main"); !errors.Is(err, ErrStale) {
			t.Fatal("dispatched while paused")
		}
	}
	resumed, err := s.SetControls(ctx, paused, false, false)
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.Begin(ctx, resumed, "codex", t.TempDir(), baseline, "main")
	if err != nil {
		t.Fatal(err)
	}
	session, err := s.SaveSession(ctx, run, "A", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := openStore(t, home)
	checkTask(t, restarted, session)
	current, err := restarted.Task(ctx, task.ProjectID, task.Issue)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.StartTurn(ctx, current); !errors.Is(err, ErrStale) {
		t.Fatal("restored stale writer")
	}
	if _, err := restarted.Begin(ctx, current, "codex", t.TempDir(), baseline, "main"); !errors.Is(err, ErrStale) {
		t.Fatal("opened replacement writer")
	}
	cancelled, err := restarted.SetControls(ctx, current, false, true)
	if err != nil || !cancelled.Cancelled {
		t.Fatal("cancellation not saved")
	}
	if _, err := restarted.SetControls(ctx, cancelled, false, false); !errors.Is(err, ErrStale) {
		t.Fatal("cancelled task resumed")
	}
	checkTask(t, openStore(t, home), cancelled)
	pending := claim(t, restarted, task.ProjectID, 2)
	cancelled, err = restarted.SetControls(ctx, pending, false, true)
	if err != nil || cancelled.Pending || !cancelled.Cancelled {
		t.Fatal("cancelled action still pending")
	}
	checkTask(t, restarted, cancelled)
}

func TestBlockingAndRedaction(t *testing.T) {
	home := t.TempDir()
	ctx := t.Context()
	s := openStore(t, home)
	id := register(t, s)
	pending := claim(t, s, id, 1)
	blocked, err := s.Finish(ctx, pending, Outcome{Reason: "authorization"})
	if err != nil || blocked.Phase != "Blocked" || blocked.Pending || blocked.RunID != 0 {
		t.Fatal("pending block did not consume the action")
	}
	checkTask(t, s, blocked)
	run, err := s.Begin(ctx, claim(t, s, id, 2), "codex", t.TempDir(), baseline, "main")
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range []Outcome{
		{Reason: "url=https://user:synthetic-secret@example.org"},
		{Reason: "ambiguous", Branch: "https://user:synthetic-secret@example.org"},
		{PullRequest: 1, HeadSHA: "truncated", Branch: "topic"},
		{PullRequest: 1, HeadSHA: head, Branch: "topic"},
		{PullRequest: 1, Reason: "ambiguous"},
	} {
		if _, err := s.Finish(ctx, run, result); err == nil || strings.Contains(err.Error(), "synthetic-secret") {
			t.Fatal("accepted or exposed invalid outcome")
		}
		checkTask(t, s, run)
	}
	interrupted, err := s.Finish(ctx, run, Outcome{Reason: "workspace"})
	if err != nil || interrupted.Reason != "workspace" || interrupted.Phase != "Blocked" {
		t.Fatal("could not block failed preparation")
	}
	checkTask(t, s, interrupted)
	data, err := os.ReadFile(filepath.Join(home, "batonic.db"))
	if err != nil || bytes.Contains(data, []byte("synthetic-secret")) {
		t.Fatal("stored a raw diagnostic")
	}
}

func TestRollbackTaskTransitions(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, t.TempDir())
	runSQL := func(query string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	id := register(t, s)
	runSQL("CREATE TRIGGER stop_claim BEFORE INSERT ON pending_actions BEGIN SELECT RAISE(ABORT,'stop'); END;")
	if _, _, err := s.Claim(ctx, id, 1); err == nil {
		t.Fatal("expected claim rollback")
	}
	if _, err := s.Task(ctx, id, 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("claim partially persisted")
	}
	runSQL("DROP TRIGGER stop_claim;")
	pending := claim(t, s, id, 1)
	runSQL("CREATE TRIGGER stop_change BEFORE UPDATE ON tasks BEGIN SELECT RAISE(ABORT,'stop'); END;")
	if _, err := s.Begin(ctx, pending, "codex", t.TempDir(), baseline, "main"); err == nil {
		t.Fatal("expected transition rollback")
	}
	checkTask(t, s, pending)
}

func TestMigrateRegistrations(t *testing.T) {
	home := t.TempDir()
	s := openStore(t, home)
	id := register(t, s)
	if _, err := s.db.ExecContext(t.Context(), "DROP TABLE gitlab_bots; DROP TABLE runs; DROP TABLE pending_actions; DROP TABLE tasks; PRAGMA user_version=1;"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	claim(t, openStore(t, home), id, 1)
}

func TestTaskSettingsMigration(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	db := openStore(t, home)
	task := trackedPR(t, db)
	pending := claim(t, db, task.ProjectID, task.Issue+1)
	if _, err := db.db.ExecContext(ctx, "DROP TABLE task_settings; PRAGMA user_version=11"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadDashboard(ctx, home, task.Issue); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	checkTask(t, db, task)
	digest := strings.Repeat("a", 64)
	old, created, err := db.ClaimConfigured(ctx, task.ProjectID, task.Issue, 100, digest)
	if err != nil || created || old.SettingsDigest != "" {
		t.Fatal("legacy run acquired new settings")
	}
	pending.SettingsDigest = digest
	active, err := db.Begin(ctx, pending, "codex", t.TempDir(), baseline, "main")
	if err != nil || active.SettingsDigest != digest {
		t.Fatal(err)
	}
	replay, created, err := db.ClaimConfigured(ctx, pending.ProjectID, pending.Issue, 100, strings.Repeat("b", 64))
	if err != nil || created || replay.SettingsDigest != digest {
		t.Fatal("replay replaced settings")
	}
}

func TestIssueIdentityMigration(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	db := openStore(t, home)
	original := trackedPR(t, db)
	if _, err := db.db.ExecContext(ctx, "DROP TABLE task_issues; PRAGMA user_version=15"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadStatus(ctx, home, false, original.Issue); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	checkTask(t, db, original)
	digest := strings.Repeat("b", 64)
	fresh, created, err := db.ClaimConfigured(ctx, original.ProjectID, original.Issue+1, 101, digest)
	if err != nil || !created || fresh.IssueID != 101 {
		t.Fatal(fresh, err)
	}
	replay, created, err := db.ClaimConfigured(ctx, fresh.ProjectID, fresh.Issue, 102, digest)
	if err != nil || created || replay.IssueID != 101 {
		t.Fatal(replay, err)
	}
	replay.IssueID = 102
	if _, err = db.Begin(ctx, replay, "codex", t.TempDir(), baseline, "main"); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	checkTask(t, db, fresh)
}
