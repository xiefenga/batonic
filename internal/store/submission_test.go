package store

import (
	"errors"
	"testing"
)

func TestSubmissionReservation(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := trackedPR(t, db)
	task = ok(db.BeginRun(ctx, task, "review", "codex", t.TempDir()))
	task = ok(db.SaveSession(ctx, task, "review-A", nil))
	task = ok(db.StartTurn(ctx, task))
	if err := db.RecordSubmission(ctx, task, 23, false); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordSubmission(ctx, task, 23, false); !errors.Is(err, ErrStale) {
		t.Fatal("duplicate attempt", err)
	}
	if _, err := db.StartTurn(ctx, task); !errors.Is(err, ErrStale) {
		t.Fatal("ordinary turn bypassed submission guard", err)
	}
	if _, err := db.StartSubmissionRetry(ctx, task, 24, 3, 10); !errors.Is(err, ErrStale) {
		t.Fatal("different actor", err)
	}
	retry := ok(db.StartSubmissionRetry(ctx, task, 23, 3, 10))
	if _, err := db.StartSubmissionRetry(ctx, task, 23, 3, 10); !errors.Is(err, ErrStale) {
		t.Fatal("duplicate dispatch", err)
	}
	if err := db.RecordSubmission(ctx, task, 23, true); !errors.Is(err, ErrStale) {
		t.Fatal("late release", err)
	}
	if err := db.ConfirmExit(ctx, retry); err != nil {
		t.Fatal(err)
	}
	blocked := ok(db.EndRun(ctx, retry, "", "interrupted"))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	resumed := ok(db.ResumeReview(ctx, blocked))
	resumed = ok(db.SaveSession(ctx, resumed, "review-A", nil))
	resumed = ok(db.StartSubmissionRetry(ctx, resumed, 23, 4, 10))
	if _, err := db.StartSubmissionRetry(ctx, resumed, 23, 4, 10); !errors.Is(err, ErrStale) {
		t.Fatal("restart reset budget", err)
	}
	sub, err := db.ReviewSubmission(ctx, resumed, 23)
	if err != nil || sub.Retries != 2 || sub.Turns != 3 || resumed.RunID == retry.RunID || resumed.RepairRounds != 0 {
		t.Fatal(sub, resumed, err)
	}
}

func TestDiscussionFence(t *testing.T) {
	ctx, home, ok := t.Context(), t.TempDir(), mustTask(t)
	db := openStore(t, home)
	task := trackedPR(t, db)
	task = ok(db.BeginRun(ctx, task, "review", "codex", t.TempDir()))
	task = ok(db.SaveSession(ctx, task, "review-A", nil))
	task = ok(db.StartTurn(ctx, task))
	if err := db.BeginDiscussion(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := db.BeginDiscussion(ctx, task); !errors.Is(err, ErrStale) {
		t.Fatal("duplicate note", err)
	}
	if err := db.RecordSubmission(ctx, task, 23, false); !errors.Is(err, ErrStale) {
		t.Fatal("approval raced pending note", err)
	}
	if err := db.ConfirmOptionalDiscussion(ctx, task); err != nil {
		t.Fatal(err)
	}
	sub, err := db.ReviewSubmission(ctx, task, 23)
	if err != nil || sub.Attempted || sub.Possible || sub.Retries != 0 {
		t.Fatal(sub, err)
	}
	if err := db.BeginDiscussion(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartSubmissionRetry(ctx, task, 23, 2, 10); !errors.Is(err, ErrStale) {
		t.Fatal("retried pending note", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	sub, err = db.ReviewSubmission(ctx, task, 23)
	if err != nil || !sub.Discussion || !sub.Attempted || !sub.Possible || sub.Retries != 0 {
		t.Fatal(sub, err)
	}
}
