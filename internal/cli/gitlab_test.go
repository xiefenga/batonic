package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/zalando/go-keyring"
)

func TestGitLabRotation(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	ctx := t.Context()
	home := t.TempDir()
	db, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	c := checkout{t.TempDir(), "team/sub/demo", "Alex", "alex@example.org"}
	project := gitlab.Project{Host: "https://gitlab.example.org", Repository: c.repository, Owner: "alex"}
	reviewerID := int64(3)
	verify := func(_ context.Context, role, token string) (gitlab.Binding, []string, error) {
		if !strings.HasPrefix(token, role+"-secret") {
			t.Fatal("wrong role")
		}
		id := int64(2)
		if role == "Reviewer" {
			id = reviewerID
		}
		return gitlab.Binding{Project: project, ProjectID: 41, OwnerID: 1, Role: role, Bot: gitlab.Bot{ID: id, Name: "alex Batonic " + role, Username: "project_41_bot_" + role, Email: role + "@example.org"}}, []string{"protection gap"}, nil
	}
	register := func(version string) error {
		var guide bytes.Buffer
		_, err := registerGitLab(ctx, db, c, project, strings.NewReader("Coder-secret"+version+"\nReviewer-secret"+version+"\n"), &guide, verify)
		if strings.Contains(guide.String(), "secret") || err != nil && strings.Contains(err.Error(), "secret") {
			t.Fatal("secret leaked")
		}
		if err == nil && !strings.Contains(guide.String(), "protection gap") {
			t.Fatal("missing warning")
		}
		return err
	}
	if err := register("1"); err != nil {
		t.Fatal(err)
	}
	old, err := db.FindGitLab(ctx, c.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{1, 2, 4} {
		reviewerID = id
		if err := register("2"); err == nil {
			t.Fatal("accepted changed identity")
		}
		for _, role := range []string{"Coder", "Reviewer"} {
			if token, e := old.Token(role).Get(); e != nil || token != role+"-secret1" {
				t.Fatal("overwrote active credential")
			}
		}
	}
	reviewerID = 3
	if err := register("2"); err != nil {
		t.Fatal(err)
	}
	current, err := db.FindGitLab(ctx, c.path)
	if err != nil || current.ID != old.ID || current.Version == old.Version {
		t.Fatal("rotation failed")
	}
	for _, role := range []string{"Coder", "Reviewer"} {
		if token, e := current.Token(role).Get(); e != nil || token != role+"-secret2" {
			t.Fatal("missing replacement")
		}
		if _, e := old.Token(role).Get(); e == nil {
			t.Fatal("old token retained")
		}
	}
	if _, err := db.RegisterGitLab(ctx, old, "stale"); err == nil {
		t.Fatal("accepted stale registration")
	}
	raw, err := os.ReadFile(filepath.Join(home, "batonic.db"))
	if err != nil || bytes.Contains(raw, []byte("-secret")) {
		t.Fatal("check database for secret material")
	}
}

func TestGitLabRegistrationRedactsFailure(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	verify := func(_ context.Context, role, token string) (gitlab.Binding, []string, error) {
		return gitlab.Binding{}, nil, errors.New("transport error: " + token)
	}
	var guide bytes.Buffer
	_, err = registerGitLab(t.Context(), db, checkout{path: t.TempDir()}, gitlab.Project{}, strings.NewReader("coder-secret\nreviewer-secret\n"), &guide, verify)
	if err == nil || strings.Contains(guide.String()+err.Error(), "secret") {
		t.Fatal("unsafe registration error")
	}
}
