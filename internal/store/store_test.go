package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func project(path string) Project {
	return Project{
		Path: path, Host: "github.com", Repository: "org/repo", OwnerID: 10, RepositoryID: 11,
		OwnerLogin: "alex", AuthorName: "Alex", AuthorEmail: "alex@example.org",
		Coder:    App{12, 13, 14, "code", "code[bot]", "github.com/10/12/Coder"},
		Reviewer: App{15, 16, 17, "review", "review[bot]", "github.com/10/15/Reviewer"},
	}
}

func openStore(t *testing.T, home string) *Store {
	t.Helper()
	s, err := Open(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestRegistration(t *testing.T) {
	ctx := t.Context()
	home := filepath.Join(t.TempDir(), "private #1 %")
	s := openStore(t, home)
	p := project(t.TempDir())
	id, err := s.Register(ctx, p)
	if err != nil || id < 1 {
		t.Fatalf("id=%d err=%v", id, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, home)
	if other, err := s.Register(ctx, p); err != nil || other != id {
		t.Fatalf("repeat id=%d err=%v", other, err)
	}
	p.ID = id
	got, err := s.Find(ctx, p.Path)
	if err != nil || got != p {
		t.Fatalf("unexpected registration %v %v", got, err)
	}
	for _, change := range []func(*Project){
		func(p *Project) { p.Path = t.TempDir(); p.ID = 0 },
		func(p *Project) { p.Host = "example.org" },
		func(p *Project) { p.RepositoryID++ },
		func(p *Project) { p.OwnerLogin = "someone" },
		func(p *Project) { p.Coder.BotID = p.Reviewer.BotID },
		func(p *Project) { p.Reviewer.InstallationID = p.Coder.InstallationID },
		func(p *Project) { p.Coder, p.Reviewer = p.Reviewer, p.Coder },
		func(p *Project) { p.Reviewer.KeyRef = "synthetic-token" },
		func(p *Project) { p.Coder.KeyRef = "-----BEGIN PRIVATE KEY-----" },
	} {
		q := p
		change(&q)
		if _, err := s.Register(ctx, q); err == nil {
			t.Fatal("accepted changed registration")
		}
	}
	if got, err = s.Find(ctx, p.Path); err != nil || got != p {
		t.Fatal("registration was changed")
	}
	data, err := os.ReadFile(filepath.Join(home, "batonic.db"))
	if err != nil || !bytes.Contains(data, []byte(p.Coder.KeyRef)) || bytes.Contains(data, []byte("synthetic-token")) || bytes.Contains(data, []byte("PRIVATE KEY")) {
		t.Fatal("expected only credential references")
	}
}

func TestRollbackAndVersion(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	s := openStore(t, home)
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER stop_insert BEFORE INSERT ON project_apps WHEN NEW.role='Reviewer' BEGIN SELECT RAISE(ABORT,'stop'); END;`); err != nil {
		t.Fatal(err)
	}
	p := project(t.TempDir())
	if _, err := s.Register(ctx, p); err == nil {
		t.Fatal("expected rollback")
	}
	if _, err := s.Find(ctx, p.Path); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM project_apps").Scan(&count); err != nil || count != 0 {
		t.Fatal("partial binding")
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version=99"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, home); err == nil {
		t.Fatal("accepted newer schema")
	}
}
