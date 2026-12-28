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

func TestGitLabV4DefaultsToStrict(t *testing.T) {
	ctx, home, path := t.Context(), t.TempDir(), t.TempDir()
	s := openStore(t, home)
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE gitlab_bots DROP COLUMN ca_pem; ALTER TABLE gitlab_bots DROP COLUMN allow_http; ALTER TABLE gitlab_bots DROP COLUMN allow_advertised_origin_mismatch;
 PRAGMA user_version=4;
 INSERT INTO projects VALUES(1,?,'https://gitlab.example','team/sub/demo',41,1,'alex','Alex','alex@example.org');
 INSERT INTO gitlab_bots VALUES(1,2,'project_41_bot_a','a@example.org',3,'project_41_bot_b','b@example.org','original');`, path); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, home)
	p, err := s.FindGitLab(ctx, path)
	if err != nil || p.AllowHTTP || p.AllowAdvertisedOriginMismatch || p.Version != "original" || p.ProjectID != 41 {
		t.Fatalf("unexpected migration: %+v %v", p, err)
	}
	p.AllowAdvertisedOriginMismatch = true
	p.Version = "replacement"
	if _, err := s.RegisterGitLab(ctx, p, "original"); err == nil {
		t.Fatal("rotation broadened trust")
	}
}

func TestGitLabV5AbsoluteDNSRotation(t *testing.T) {
	ctx, home, path := t.Context(), t.TempDir(), t.TempDir()
	const origin = "https://gitlab.example."
	s := openStore(t, home)
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE gitlab_bots DROP COLUMN ca_pem; ALTER TABLE gitlab_bots DROP COLUMN allow_http;
 PRAGMA user_version=5;
 INSERT INTO projects VALUES(1,?,?,'team/sub/demo',41,1,'alex','Alex','alex@example.org');
 INSERT INTO gitlab_bots VALUES(1,2,'project_41_bot_a','a@example.org',3,'project_41_bot_b','b@example.org','original',1);`, path, origin); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, home)
	p, err := s.FindGitLab(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if p.Host != origin || p.AllowHTTP || !p.AllowAdvertisedOriginMismatch ||
		p.Token("Coder").Reference() != "gitlab/https://gitlab.example./41/1/Coder/2/original" ||
		p.Token("Reviewer").Reference() != "gitlab/https://gitlab.example./41/1/Reviewer/3/original" {
		t.Fatal("migration changed the origin, transport policy or credential references")
	}
	p.Version = "replacement"
	if paths, err := s.Enabled(ctx); err != nil || len(paths) != 0 {
		t.Fatal(paths, err)
	}
	if err := s.SetEnabled(ctx, path, true); err != nil {
		t.Fatal(err)
	}
	changed := p
	changed.Host = "https://gitlab.example"
	if _, err := s.RegisterGitLab(ctx, changed, "original"); err == nil {
		t.Fatal("rotation dropped the DNS root dot")
	}
	if _, err := s.RegisterGitLab(ctx, p, "original"); err != nil {
		t.Fatal(err)
	}
	if paths, err := s.Enabled(ctx); err != nil || paths[p.ID] != path {
		t.Fatal(paths, err)
	}
	if got, err := s.FindGitLab(ctx, path); err != nil || got != p {
		t.Fatalf("rotation failed to preserve the original binding: %v", err)
	}
}
