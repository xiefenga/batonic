package store

import (
	"errors"
	"reflect"
	"testing"
)

func TestAutoMergeConsentUpgrade(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	s := openStore(t, home)
	task := mustTask(t)(s.Transition(ctx, trackedPR(t, s), "AwaitingMerge", "", ""))
	w := waitingWrite(task)
	if err := s.BindMerger(ctx, task.ProjectID, w.Identity, MergerBinding{BotID: w.Identity.MergerID, Generation: "original"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.WaitForMerge(ctx, task, w, baseline, "original"); err != nil {
		t.Fatal(err)
	}
	original, err := s.WaitingMerges(ctx, task.ProjectID, task.Target)
	if err != nil || len(original) != 1 || original[0].Automatic {
		t.Fatal(original, err)
	}
	if _, err := s.db.ExecContext(ctx, `DROP TRIGGER expire_task_merge_consent; DROP TABLE task_merge_consent; DROP TABLE merge_withdrawals; PRAGMA user_version=26;`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := ReadStatus(ctx, home, true, task.Issue)
	if err != nil || len(before) != 1 || before[0].MergeState != "waiting" {
		t.Fatal(before, err)
	}
	s = openStore(t, home)
	after, err := ReadStatus(ctx, home, true, task.Issue)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal(after, err)
	}
	checkTask(t, s, task)
	choice, rev, err := s.AutoMergeConsent(ctx, task)
	if err != nil || rev != 0 || choice.Off || choice.OptIn != nil {
		t.Fatal(choice, rev, err)
	}
	set := func(task Task, rev int64, on bool, want error) {
		t.Helper()
		if err := s.SetAutoMergeConsent(ctx, task, rev, "squash", on); !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	set(task, 0, true, ErrStale)
	if _, err = s.db.ExecContext(ctx, "INSERT INTO enabled_projects VALUES(?)", task.ProjectID); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Task){
		func(t *Task) { t.ID++ }, func(t *Task) { t.Version++ }, func(t *Task) { t.Target = "other" }, func(t *Task) { t.HeadSHA = baseline }, func(t *Task) { t.PullRequest++ },
	} {
		stale := task
		change(&stale)
		set(stale, 0, true, ErrStale)
	}
	set(task, 0, true, nil)
	set(task, 0, true, ErrStale)
	set(task, 1, true, nil)
	set(task, 0, false, ErrStale)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, home)
	choice, rev, err = s.AutoMergeConsent(ctx, task)
	if err != nil || rev != 1 || choice.OptIn == nil || choice.OptIn.Method != "squash" || choice.OptIn.Target != task.Target || choice.OptIn.PullRequest != task.PullRequest {
		t.Fatal(choice, rev, err)
	}
	if _, err = s.db.ExecContext(ctx, "DELETE FROM enabled_projects"); err != nil {
		t.Fatal(err)
	}
	set(task, rev, false, nil)
	preserved, err := s.WaitingMerges(ctx, task.ProjectID, task.Target)
	if err != nil || !reflect.DeepEqual(original, preserved) {
		t.Fatal(preserved, err)
	}
	task = mustTask(t)(s.SetControls(ctx, task, true, false))
	set(task, rev, true, ErrStale)
	set(task, rev+1, false, nil)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, home)
	choice, rev, err = s.AutoMergeConsent(ctx, task)
	if err != nil || rev != 3 || !choice.Off || choice.OptIn != nil {
		t.Fatal(choice, rev, err)
	}
	checkTask(t, s, task)
}

func TestAutoMergeRetarget(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, t.TempDir())
	task := trackedPR(t, s)
	if _, err := s.db.ExecContext(ctx, "INSERT INTO enabled_projects VALUES(?)", task.ProjectID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAutoMergeConsent(ctx, task, 0, "squash", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE tasks SET head_sha=?,version=version+1", baseline); err != nil {
		t.Fatal(err)
	}
	choice, _, err := s.AutoMergeConsent(ctx, task)
	if !errors.Is(err, ErrStale) || !choice.Off {
		t.Fatal(choice, err)
	}
	task = mustTask(t)(s.Task(ctx, task.ProjectID, task.Issue))
	choice, rev, err := s.AutoMergeConsent(ctx, task)
	if err != nil || choice.OptIn == nil || rev != 1 {
		t.Fatal(choice, rev, err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE tasks SET target='other',version=version+1; UPDATE tasks SET target='main',version=version+1"); err != nil {
		t.Fatal(err)
	}
	task = mustTask(t)(s.Task(ctx, task.ProjectID, task.Issue))
	choice, rev, err = s.AutoMergeConsent(ctx, task)
	if err != nil || !choice.Off || rev != 2 {
		t.Fatal(choice, rev, err)
	}
}

func TestConcurrentAutoMergeConsent(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	s := openStore(t, home)
	task := trackedPR(t, s)
	if _, err := s.db.ExecContext(ctx, "INSERT INTO enabled_projects VALUES(?)", task.ProjectID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAutoMergeConsent(ctx, task, 0, "unknown", true); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	other := openStore(t, home)
	results := make(chan error, 2)
	for _, db := range []*Store{s, other} {
		go func() {
			results <- db.SetAutoMergeConsent(ctx, task, 0, "squash", true)
		}()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrStale) {
		t.Fatalf("expected one successful confirmation and one stale confirmation, got %v and %v", first, second)
	}
	if err := other.SetAutoMergeConsent(ctx, task, 1, "", false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAutoMergeConsent(ctx, task, 1, "squash", true); !errors.Is(err, ErrStale) {
		t.Fatal("replayed opt-in after withdrawal", err)
	}
	choice, revision, err := s.AutoMergeConsent(ctx, task)
	if err != nil || revision != 2 || !choice.Off {
		t.Fatal(choice, revision, err)
	}
}
