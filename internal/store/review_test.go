package store

import (
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"
)

func mustTask(t *testing.T) func(Task, error) Task {
	t.Helper()
	return func(task Task, err error) Task {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
}

func trackedPR(t *testing.T, s *Store) Task {
	t.Helper()
	ctx, ok := t.Context(), mustTask(t)
	task := claim(t, s, register(t, s), 42)
	task = ok(s.Begin(ctx, task, "codex", t.TempDir(), baseline, "main"))
	task = ok(s.SaveSession(ctx, task, "original", map[string]string{"mode": "local"}))
	task = ok(s.StartTurn(ctx, task))
	return ok(s.Finish(ctx, task, Outcome{PullRequest: 7, Branch: "topic", HeadSHA: head}))
}

func checkTracked(t *testing.T, s *Store, project int64, want ...Task) {
	t.Helper()
	got, err := s.ListTracked(t.Context(), project)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("tracked %v, %v; expected %v", got, err, want)
	}
}

func TestMigrateVersion2(t *testing.T) {
	home, workspace := t.TempDir(), t.TempDir()
	ctx := t.Context()
	s := openStore(t, home)
	projectID := register(t, s)
	// Recreate the exact pre-review schema, including the old phase constraint.
	if _, err := s.db.ExecContext(ctx, "DROP TABLE gitlab_bots; DROP TABLE pending_actions; DROP TABLE runs; DROP TABLE tasks;"+taskSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO tasks(id,project_id,issue,coder_id,version,phase,workspace,branch,target,head_sha,pull_request)
 VALUES(1,?,42,13,5,'Reviewing',?,'topic','main',?,7)`, projectID, workspace, head); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO runs(task_id,writer,role,purpose,agent,baseline_sha,session_id,options,turns,ended_at,status,head_sha,pull_request)
 VALUES(1,'old','Coder','implementation','codex',?,'session-A','{"mode":"local"}',1,123,'verified',?,7)`, baseline, head); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO tasks(id,project_id,issue,coder_id) VALUES(2,?,43,13);
 INSERT INTO pending_actions VALUES(2,'implement');`, projectID); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, home)
	ok := mustTask(t)
	task := ok(s.Task(ctx, projectID, 42))
	if task.Version != 5 || task.Phase != "Reviewing" || task.Workspace != workspace || task.BaselineSHA != baseline || task.HeadSHA != head || task.CIStarted != 0 || task.Reviewed {
		t.Fatal("migration changed the task or started its clock")
	}
	checkTracked(t, s, projectID, task)
	if !ok(s.Task(ctx, projectID, 43)).Pending {
		t.Fatal("lost pending implementation")
	}
	ref, err := s.Session(ctx, task, "coder")
	if err != nil || ref.ID != "session-A" || ref.Agent != "codex" || ref.Workspace != workspace || ref.Options["mode"] != "local" {
		t.Fatalf("lost migrated session: %v %v", ref, err)
	}
	if ref, err := s.Session(ctx, task, "reviewer"); err != nil || ref.ID != "" {
		t.Fatal("unexpected migrated Reviewer")
	}
	task = ok(s.Transition(ctx, task, "AwaitingMerge", "", ""))
	checkTracked(t, s, projectID, task)
}

func TestReviewAndRepair(t *testing.T) {
	home, review := t.TempDir(), t.TempDir()
	ctx, ok := t.Context(), mustTask(t)
	s := openStore(t, home)
	initial := trackedPR(t, s)
	current := ok(s.ObserveCI(ctx, initial, "failed"))
	if _, err := s.BeginRun(ctx, current, "review", "codex", initial.Workspace); !errors.Is(err, ErrStale) {
		t.Fatal("shared coding and review tree")
	}
	current = ok(s.BeginRun(ctx, current, "review", "codex", review))
	if current.Phase != "RunningReview" || current.Turns != 0 || current.SessionID != "" || current.RunWorkspace != review || current.Workspace != initial.Workspace {
		t.Fatal("invalid review reservation")
	}
	checkTracked(t, s, current.ProjectID)
	if _, err := s.SaveSession(ctx, current, "original", initial.Options); !errors.Is(err, ErrStale) {
		t.Fatal("Reviewer inherited Coder session")
	}
	reviewerOptions := map[string]string{"mode": "reader"}
	current = ok(s.SaveSession(ctx, current, "review-A", reviewerOptions))
	current = ok(s.StartTurn(ctx, current))
	current = ok(s.EndRun(ctx, current, head, ""))
	if !current.Reviewed || current.ReviewSHA != head || current.RepairRounds != 0 {
		t.Fatal("review did not bind exact head")
	}
	checkTracked(t, s, current.ProjectID, current)
	if _, err := s.BeginRun(ctx, current, "review", "codex", review); !errors.Is(err, ErrStale) {
		t.Fatal("duplicate review")
	}
	if _, err := s.BeginRun(ctx, current, "repair", "different-agent", initial.Workspace); !errors.Is(err, ErrStale) {
		t.Fatal("changed coder")
	}
	current = ok(s.BeginRun(ctx, current, "repair", "codex", initial.Workspace))
	if current.RepairRounds != 0 || current.Phase != "Repairing" {
		t.Fatal("charged at reservation")
	}
	if _, err := s.SaveSession(ctx, current, "replacement", initial.Options); !errors.Is(err, ErrStale) {
		t.Fatal("replaced coder")
	}
	if _, err := s.SaveSession(ctx, current, "original", reviewerOptions); !errors.Is(err, ErrStale) {
		t.Fatal("changed coder options")
	}
	resumed := ok(s.SaveSession(ctx, current, "original", initial.Options))
	current = ok(s.StartTurn(ctx, resumed))
	if _, err := s.StartTurn(ctx, resumed); !errors.Is(err, ErrStale) {
		t.Fatal("replayed repair dispatch")
	}
	current = ok(s.StartTurn(ctx, current))
	if current.RepairRounds != 1 || current.Turns != 2 {
		t.Fatal("double-charged a continuation")
	}
	if _, err := s.EndRun(ctx, current, head, ""); !errors.Is(err, ErrStale) {
		t.Fatal("old head completed repair")
	}
	next := strings.Repeat("b", 40)
	current = ok(s.EndRun(ctx, current, next, ""))
	if current.HeadSHA != next || current.Reviewed || current.ReviewSHA != head || current.CIStarted != 0 || current.CIState != "" || current.BaselineSHA != baseline || current.Workspace != initial.Workspace {
		t.Fatal("repair lost baseline or retained old evidence")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, home)
	checkTracked(t, s, current.ProjectID, current)
	if ref, err := s.Session(ctx, current, "Reviewer"); err != nil || ref.ID != "review-A" || !maps.Equal(ref.Options, reviewerOptions) || ref.Workspace != review {
		t.Fatal("review session lost")
	}
	current = ok(s.BeginRun(ctx, current, "review", "codex", review))
	if _, err := s.SaveSession(ctx, current, "review-A", initial.Options); !errors.Is(err, ErrStale) {
		t.Fatal("changed settings on resume")
	}
	if _, err := s.SaveSession(ctx, current, "review-B", nil); !errors.Is(err, ErrStale) {
		t.Fatal("fresh reviewer dropped pinned options")
	}
	current = ok(s.SaveSession(ctx, current, "review-B", reviewerOptions))
	current = ok(s.StartTurn(ctx, current))
	current = ok(s.EndRun(ctx, current, "", ""))
	if ref, err := s.Session(ctx, current, "Reviewer"); err != nil || ref.ID != "review-B" {
		t.Fatal("fresh review not saved")
	}
	if ref, err := s.Session(ctx, current, "Coder"); err != nil || ref.ID != "original" || !maps.Equal(ref.Options, initial.Options) {
		t.Fatal("fresh review affected Coder")
	}
}

func TestCIAndCompletion(t *testing.T) {
	ctx, ok := t.Context(), mustTask(t)
	s := openStore(t, t.TempDir())
	current := trackedPR(t, s)
	current = ok(s.ObserveCI(ctx, current, "absent"))
	if current.CIStarted == 0 || current.CIState != "absent" {
		t.Fatal("missing first observation")
	}
	started := current.CIStarted
	for _, state := range []string{"absent", "pending", "absent", "absent"} {
		current = ok(s.ObserveCI(ctx, current, state))
	}
	if current.CIStarted != started || current.CIState != "empty" {
		t.Fatal("forgot an observed check or reset CI clock")
	}
	stale := current
	stale.HeadSHA = baseline
	if _, err := s.ObserveCI(ctx, stale, "passed"); !errors.Is(err, ErrStale) {
		t.Fatal("stale CI accepted")
	}
	if _, err := s.Transition(ctx, stale, "Done", "", "closed"); !errors.Is(err, ErrStale) {
		t.Fatal("stale completion")
	}
	current = ok(s.Transition(ctx, current, "AwaitingMerge", "", ""))
	current = ok(s.Transition(ctx, current, "Reviewing", "", ""))
	current = ok(s.BeginRun(ctx, current, "repair", "codex", current.Workspace))
	if _, err := s.EndRun(ctx, current, "", "synthetic-secret"); err == nil {
		t.Fatal("accepted raw diagnostic")
	}
	current = ok(s.EndRun(ctx, current, "", "session"))
	if current.RepairRounds != 0 || current.Phase != "Blocked" {
		t.Fatal("charged failed restoration")
	}
	checkTracked(t, s, current.ProjectID, current)
	if _, err := s.BeginRun(ctx, current, "repair", "codex", current.Workspace); !errors.Is(err, ErrStale) {
		t.Fatal("replayed blocked repair")
	}
	current = ok(s.Transition(ctx, current, "Done", "merged", "open"))
	if current.IssueState != "open" || current.Phase != "Done" {
		t.Fatal("merge incorrectly implied issue closure")
	}
	checkTask(t, s, current)
	checkTracked(t, s, current.ProjectID)
}

func TestConcurrentRunAndCancellation(t *testing.T) {
	ctx, ok := t.Context(), mustTask(t)
	home, review := t.TempDir(), t.TempDir()
	s := openStore(t, home)
	other := openStore(t, home)
	task := trackedPR(t, s)
	type reservation struct {
		task Task
		err  error
	}
	done := make(chan reservation, 2)
	for _, db := range []*Store{s, other} {
		go func() { task, err := db.BeginRun(ctx, task, "review", "codex", review); done <- reservation{task, err} }()
	}
	started, duplicate := <-done, <-done
	if started.err != nil {
		started, duplicate = duplicate, started
	}
	if started.err != nil || !errors.Is(duplicate.err, ErrStale) {
		t.Fatalf("reservations: %v %v", started.err, duplicate.err)
	}
	cancelled := ok(s.SetControls(ctx, started.task, false, true))
	for _, db := range []*Store{s, other} {
		if _, err := db.SaveSession(ctx, started.task, "review", nil); !errors.Is(err, ErrStale) {
			t.Fatal("cancelled session persisted")
		}
		if _, err := db.EndRun(ctx, cancelled, "", "interrupted"); !errors.Is(err, ErrStale) {
			t.Fatal("cancelled run overwritten")
		}
	}
	checkTracked(t, s, task.ProjectID)
	owner, outsider := s, other
	if started.task.writer != s.writer {
		owner, outsider = other, s
	}
	if _, err := outsider.FinishStopped(ctx, started.task, "interrupted", true); !errors.Is(err, ErrStale) {
		t.Fatal("foreign writer sealed reservation", err)
	}
	held := ok(owner.FinishStopped(ctx, started.task, "interrupted", false))
	if held.Reason != "termination_unconfirmed" {
		t.Fatal("zero turns mistaken for no launch")
	}
	var active int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM runs WHERE id=? AND ended_at IS NULL", cancelled.RunID).Scan(&active); err != nil || active != 1 {
		t.Fatal("writer released before exit")
	}
	if err := owner.ConfirmExit(ctx, started.task); err != nil {
		t.Fatal(err)
	}
	ok(owner.FinishStopped(ctx, started.task, "interrupted", false))
	var status string
	if err := s.db.QueryRowContext(ctx, "SELECT status FROM runs WHERE id=?", cancelled.RunID).Scan(&status); err != nil || status != "cancelled" {
		t.Fatal("cancelled review still active")
	}
}

func TestConcurrentReviewContinuation(t *testing.T) {
	ctx, ok := t.Context(), mustTask(t)
	home := t.TempDir()
	s, other := openStore(t, home), openStore(t, home)
	active := ok(s.BeginRun(ctx, trackedPR(t, s), "review", "codex", t.TempDir()))
	active = ok(s.SaveSession(ctx, active, "review-A", nil))
	active = ok(s.StartTurn(ctx, active))
	blocked := ok(s.EndRun(ctx, active, "", "interrupted"))

	done := make(chan error, 2)
	for _, db := range []*Store{s, other} {
		go func() {
			_, err := db.ResumeReview(ctx, blocked)
			done <- err
		}()
	}
	first, second := <-done, <-done
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrStale) {
		t.Fatalf("expected one reservation and one stale request, got %v and %v", first, second)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM runs WHERE task_id=? AND role='Reviewer' AND
		((id=? AND status='blocked' AND reason='interrupted' AND session_id='review-A' AND turns=1)
		OR (id>? AND purpose='resume_review' AND turns=0))`, blocked.ID, blocked.RunID, blocked.RunID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("review history: %d rows, %v", count, err)
	}
}

func TestFreshGitLabReviewHistory(t *testing.T) {
	ctx, ok := t.Context(), mustTask(t)
	s := openStore(t, t.TempDir())
	active := ok(s.BeginRun(ctx, trackedPR(t, s), "review", "codex", t.TempDir()))
	active = ok(s.SaveSession(ctx, active, "old-review", nil))
	active = ok(s.StartTurn(ctx, active))
	blocked := ok(s.EndRun(ctx, active, "", "uncertain"))
	if _, err := s.FreshGitLabReview(ctx, blocked); !errors.Is(err, ErrStale) {
		t.Fatal("accepted GitHub recovery", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO gitlab_bots(project_id,coder_id,coder_login,coder_email,reviewer_id,reviewer_login,reviewer_email,credential_version)
 VALUES(?,13,'coder','coder@example.org',14,'reviewer','reviewer@example.org','fixture')`, blocked.ProjectID); err != nil {
		t.Fatal(err)
	}
	fresh := ok(s.FreshGitLabReview(ctx, blocked))
	if _, err := s.FreshGitLabReview(ctx, blocked); !errors.Is(err, ErrStale) {
		t.Fatal("accepted replay", err)
	}
	if _, err := s.SaveSession(ctx, fresh, "old-review", nil); !errors.Is(err, ErrStale) {
		t.Fatal("reused uncertain session", err)
	}
	fresh = ok(s.SaveSession(ctx, fresh, "new-review", nil))
	fresh = ok(s.StartTurn(ctx, fresh))
	fresh = ok(s.EndRun(ctx, fresh, "", "review_missing"))
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM runs WHERE task_id=? AND role='Reviewer' AND
 status='blocked' AND ended_at IS NOT NULL AND turns=1 AND baseline_sha=? AND head_sha=? AND
 ((id=? AND purpose='review' AND reason='uncertain' AND session_id='old-review')
 OR (id=? AND purpose='fresh_review' AND reason='review_missing' AND session_id='new-review'))`, blocked.ID, head, head, blocked.RunID, fresh.RunID).Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
}

func TestStalledReviewRequiresExit(t *testing.T) {
	ctx, ok := t.Context(), mustTask(t)
	s := openStore(t, t.TempDir())
	active := ok(s.BeginRun(ctx, trackedPR(t, s), "review", "codex", t.TempDir()))
	active = ok(s.SaveSession(ctx, active, "review-A", nil))
	active = ok(s.StartTurn(ctx, active))
	if _, err := s.StallReview(ctx, active, ""); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if err := s.ConfirmExit(ctx, active); err != nil {
		t.Fatal(err)
	}
	blocked := ok(s.StallReview(ctx, active, ""))
	if _, err := s.db.ExecContext(ctx, "UPDATE run_recovery SET exited=0 WHERE run_id=?", blocked.RunID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResumeStalledReview(ctx, blocked); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
}

func TestUpgradeMissingReview(t *testing.T) {
	ctx, ok := t.Context(), mustTask(t)
	home := t.TempDir()
	s := openStore(t, home)
	active := ok(s.BeginRun(ctx, trackedPR(t, s), "review", "codex", t.TempDir()))
	active = ok(s.SaveSession(ctx, active, "review-A", nil))
	active = ok(s.StartTurn(ctx, active))
	if err := s.ConfirmExit(ctx, active); err != nil {
		t.Fatal(err)
	}
	old := ok(s.EndRun(ctx, active, "", MissingReview))
	if _, err := s.db.ExecContext(ctx, "DROP TABLE fetch_failures; DROP TABLE review_inputs; DROP TABLE coding_issues; DROP TABLE publication_effects; PRAGMA user_version=13"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, home)
	if _, err := s.ResumeStalledReview(ctx, old); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if _, first, err := s.StalledInputs(ctx, old, "existing"); err != nil || !first {
		t.Fatal(first, err)
	}
	if prior, first, err := s.StalledInputs(ctx, old, "new"); err != nil || first || prior != "existing" {
		t.Fatal(prior, first, err)
	}
	next := ok(s.ResumeStalledReview(ctx, old))
	next = ok(s.SaveSession(ctx, next, "review-A", nil))
	next = ok(s.StartTurn(ctx, next))
	if err := s.ConfirmExit(ctx, next); err != nil {
		t.Fatal(err)
	}
	ok(s.EndRun(ctx, next, head, ""))
	if _, err := s.ResumeStalledReview(ctx, old); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
}

func TestUpgradeReviewAndCodingSchemas(t *testing.T) {
	for _, layout := range []string{"coding", "review"} {
		t.Run(layout, func(t *testing.T) {
			ctx, ok := t.Context(), mustTask(t)
			home := t.TempDir()
			s := openStore(t, home)
			task := trackedPR(t, s)
			active := ok(s.BeginRun(ctx, task, "review", "codex", t.TempDir()))
			active = ok(s.SaveSession(ctx, active, "review-A", nil))
			active = ok(s.StartTurn(ctx, active))
			if err := s.ConfirmExit(ctx, active); err != nil {
				t.Fatal(err)
			}
			if layout == "review" {
				ok(s.StallReview(ctx, active, "existing"))
				if _, err := s.db.ExecContext(ctx, "DROP TABLE fetch_failures; DROP TABLE coding_issues; DROP TABLE publication_effects; PRAGMA user_version=14"); err != nil {
					t.Fatal(err)
				}
			} else {
				ok(s.EndRun(ctx, active, "", MissingReview))
				if _, err := s.db.ExecContext(ctx, "INSERT INTO coding_issues VALUES(?,?)", task.ID, strings.Repeat("a", 64)); err != nil {
					t.Fatal(err)
				}
				if err := s.RecordPublicationEffect(ctx, task); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.ExecContext(ctx, "DROP TABLE fetch_failures; DROP TABLE review_inputs; PRAGMA user_version=14"); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openStore(t, home)
			got := ok(s.Task(ctx, task.ProjectID, task.Issue))
			prior, first, err := s.StalledInputs(ctx, got, "baseline")
			if err != nil || first != (layout == "coding") {
				t.Fatal(prior, first, err)
			}
			if layout == "review" && prior != "existing" {
				t.Fatal(prior)
			}
			var recorded bool
			if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM publication_effects WHERE run_id=?)", task.RunID).Scan(&recorded); err != nil {
				t.Fatal(err)
			}
			if layout == "coding" && (!recorded || got.IssueDigest != strings.Repeat("a", 64)) {
				t.Fatal("lost coding records")
			}
		})
	}
}

func TestUpgradeVersion15Recovery(t *testing.T) {
	for _, layout := range []string{"review", "fetch"} {
		t.Run(layout, func(t *testing.T) {
			ctx, ok := t.Context(), mustTask(t)
			home := t.TempDir()
			db := openStore(t, home)
			task := trackedPR(t, db)
			active := ok(db.BeginRun(ctx, task, "review", "codex", t.TempDir()))
			active = ok(db.SaveSession(ctx, active, "review-A", nil))
			active = ok(db.StartTurn(ctx, active))
			if err := db.ConfirmExit(ctx, active); err != nil {
				t.Fatal(err)
			}
			var setup string
			if layout == "review" {
				ok(db.StallReview(ctx, active, "existing"))
				setup = "DROP TABLE fetch_failures"
			} else {
				ok(db.EndRun(ctx, active, "", MissingReview))
				fetch := ok(db.Begin(ctx, claim(t, db, task.ProjectID, 43), "agent", t.TempDir(), baseline, "main"))
				ok(db.Finish(ctx, fetch, Outcome{Reason: StartupFetch, FetchCategory: "transport", FetchDue: 9000}))
				setup = "DROP TABLE review_inputs"
			}
			if _, err := db.db.ExecContext(ctx, setup+"; PRAGMA user_version=15"); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			checkStatus := func() {
				t.Helper()
				rows, err := ReadStatus(ctx, home, true, 42)
				if err != nil || len(rows) != 1 || rows[0].RunID != active.RunID {
					t.Fatal(rows, err)
				}
				if layout == "fetch" {
					rows, err = ReadStatus(ctx, home, true, 43)
					if err != nil || len(rows) != 1 || rows[0].FetchCategory != "transport" || rows[0].FetchDue != 9000 {
						t.Fatal(rows, err)
					}
				}
			}
			checkStatus()
			db = openStore(t, home)
			checkStatus()
			got := ok(db.Task(ctx, task.ProjectID, task.Issue))
			prior, first, err := db.StalledInputs(ctx, got, "baseline")
			if err != nil || first != (layout == "fetch") || layout == "review" && prior != "existing" {
				t.Fatal(prior, first, err)
			}
		})
	}
}
