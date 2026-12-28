package store

import (
	"errors"
	"testing"
)

func TestEnabledMigration(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	db := openStore(t, home)
	p := project(t.TempDir())
	var err error
	p.ID, err = db.Register(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.db.ExecContext(ctx, "DROP TABLE enabled_projects; PRAGMA user_version=8"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = ReadStatus(ctx, home, false, 0); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	if paths, err := db.Enabled(ctx); err != nil || len(paths) != 0 {
		t.Fatal(paths, err)
	}
	if err = db.SetEnabled(ctx, t.TempDir(), true); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for range 2 {
		if err = db.SetEnabled(ctx, p.Path, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.Register(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStore(t, home)
	if paths, err := db.Enabled(ctx); err != nil || paths[p.ID] != p.Path {
		t.Fatal(paths, err)
	}
	if got, err := db.Find(ctx, p.Path); err != nil || got != p {
		t.Fatal(got, err)
	}
}
