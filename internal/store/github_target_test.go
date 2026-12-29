package store

import (
	"errors"
	"strings"
	"testing"
)

func TestGitHubTargetMigration(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	db := openStore(t, home)
	task := trackedPR(t, db)
	blocked := mustTask(t)(db.Transition(ctx, task, "Blocked", "uncertain", ""))
	if _, err := db.db.ExecContext(ctx, "DROP TABLE github_targets; PRAGMA user_version=10"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	if tip, err := db.GitHubTarget(ctx, blocked); err != nil || tip != task.BaselineSHA {
		t.Fatal(tip, err)
	}
	first, second := strings.Repeat("c", 40), strings.Repeat("d", 40)
	if err := db.AdvanceGitHubTarget(ctx, blocked, task.BaselineSHA, first); err != nil {
		t.Fatal(err)
	}
	if err := db.AdvanceGitHubTarget(ctx, blocked, task.BaselineSHA, second); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if _, err := db.RecoverGitHubReview(ctx, blocked, first); !errors.Is(err, ErrStale) {
		t.Fatal("missing exit proof", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	if tip, err := db.GitHubTarget(ctx, blocked); err != nil || tip != first {
		t.Fatal(tip, err)
	}
	checkTask(t, db, blocked)
}
