package store

import "testing"

func TestGitLabMigrationPreservesGitHub(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	s, err := Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	p := project(t.TempDir())
	p.ID, err = s.Register(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "DROP TABLE gitlab_bots; PRAGMA user_version=3"); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	migrated := openStore(t, home)
	if got, err := migrated.Find(ctx, p.Path); err != nil || got != p {
		t.Fatalf("GitHub registration changed: %v", err)
	}
	if id, err := migrated.Register(ctx, p); err != nil || id != p.ID {
		t.Fatal("GitHub re-registration failed")
	}
}
