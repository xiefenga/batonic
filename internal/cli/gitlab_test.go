package cli

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/zalando/go-keyring"
)

func TestGitLabRotation(t *testing.T) {
	for _, host := range []string{"https://gitlab.example.org", "https://gitlab.example.", "https://gitlab.example.:8443", "https://[2001:db8::1]:8443", "http://192.0.2.10:8080"} {
		t.Run(host, func(t *testing.T) { testGitLabRotation(t, host) })
	}
}

func testGitLabRotation(t *testing.T, host string) {
	cleartext := strings.HasPrefix(host, "http://")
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
	project := gitlab.Project{Host: host, Repository: c.repository, Owner: "alex", AllowAdvertisedOriginMismatch: true, AllowHTTP: cleartext}
	if strings.Contains(host, "[") {
		server := httptest.NewTLSServer(nil)
		defer server.Close()
		project.CAPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	}
	var guide bytes.Buffer
	reviewerID := int64(3)
	verify := func(project gitlab.Project, _ context.Context, role, token string) (gitlab.Binding, []string, error) {
		if cleartext && !strings.Contains(guide.String(), "tokens and code in cleartext") {
			t.Fatal("sent token before warning")
		}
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
		guide.Reset()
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
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	project.AllowAdvertisedOriginMismatch = false
	old, err := db.FindGitLab(ctx, c.path)
	if err != nil {
		t.Fatal(err)
	}
	if old.CAPEM != project.CAPEM {
		t.Fatal("lost project roots")
	}
	if project.CAPEM != "" {
		project.CAPEM += project.CAPEM
		if register("2") == nil {
			t.Fatal("rotation changed roots")
		}
		project.CAPEM = ""
	}
	if old.AllowHTTP != cleartext || old.Host != project.Host {
		t.Fatal("lost origin or consent")
	}
	if cleartext {
		project.Host = "http://192.0.2.10:8081"
		if register("2") == nil || guide.Len() != 0 {
			t.Fatal("rotation changed port")
		}
		project.Host = old.Host
		project.AllowHTTP = false
		if register("2") == nil {
			t.Fatal("missing consent")
		}
		project.AllowHTTP = true
	}
	if !old.AllowAdvertisedOriginMismatch {
		t.Fatal("lost proxy policy on restart")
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
	if err != nil || !current.AllowAdvertisedOriginMismatch || current.ID != old.ID || current.Version == old.Version {
		t.Fatal("rotation failed")
	}
	for _, role := range []string{"Coder", "Reviewer"} {
		if b := current.Binding(role); b != old.Binding(role) || !b.AllowAdvertisedOriginMismatch || b.Bot.ID != current.Token(role).BotID {
			t.Fatal("role binding changed on rotation")
		}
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
	verify := func(project gitlab.Project, _ context.Context, role, token string) (gitlab.Binding, []string, error) {
		return gitlab.Binding{}, nil, errors.New("transport error: " + token)
	}
	var guide bytes.Buffer
	_, err = registerGitLab(t.Context(), db, checkout{path: t.TempDir()}, gitlab.Project{Host: "https://gitlab.example"}, strings.NewReader("coder-secret\nreviewer-secret\n"), &guide, verify)
	if err == nil || strings.Contains(guide.String()+err.Error(), "secret") {
		t.Fatal("unsafe registration error")
	}
}

func TestGitLabRemotes(t *testing.T) {
	const host = "https://gitlab.example"
	const remote = host + "/team/sub/demo.git"
	dir := testCheckout(t)
	testGit(t, dir, "remote", "set-url", "origin", remote)
	inspect := func() error {
		_, err := inspectRemote(t.Context(), dir, func(raw string) string { return gitlab.RepositoryPath(host, raw) }, "GitLab")
		return err
	}
	if err := inspect(); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"remote.origin.pushurl", "remote.origin.url"} {
		for _, bad := range []string{"http://gitlab.example/team/sub/demo.git", "https://internal/team/sub/demo.git", host + "/team/Sub/demo.git", remote + "#", "https://user@gitlab.example/team/sub/demo.git", host + "/team%2Fsub/demo.git"} {
			testGit(t, dir, "config", key, bad)
			if inspect() == nil {
				t.Errorf("accepted %s %s", key, bad)
			}
		}
		testGit(t, dir, "config", key, remote)
	}
}

func TestGitLabHTTPFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--host", "http://192.0.2.10:8080"},
		{"--host", "http://gitlab", "--allow-advertised-origin-mismatch"},
		{"--host", "https://gitlab", "--allow-http"},
		{"--host", "http://[::1]", "--allow-http", "--ca-file", "/missing"},
		{"--host", "http://gitlab:0", "--allow-http"},
	} {
		cmd := gitLabCommand()
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetArgs(append(args, "--owner", "alex", t.TempDir()))
		if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "--allow-http") {
			t.Errorf("expected origin error for %v: %v", args, err)
		}
	}
}

type failedWarning struct{}

func (failedWarning) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestGitLabHTTPWarningRequired(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	project := gitlab.Project{Host: "http://gitlab:8080", AllowHTTP: true, Repository: "team/demo", Owner: "alex"}
	verify := func(gitlab.Project, context.Context, string, string) (gitlab.Binding, []string, error) {
		t.Fatal("transmitted token after failed warning")
		return gitlab.Binding{}, nil, nil
	}
	_, err = registerGitLab(t.Context(), db, checkout{path: t.TempDir()}, project, strings.NewReader("synthetic-a\nsynthetic-b\n"), failedWarning{}, verify)
	if err == nil || !strings.Contains(err.Error(), "warning") {
		t.Fatalf("missing warning error: %v", err)
	}
}

func TestGitLabRegistrationRejectsIncludedRemoteProxy(t *testing.T) {
	dir := testCheckout(t)
	testGit(t, dir, "remote", "set-url", "origin", "https://gitlab.example/team/demo.git")
	include := filepath.Join(dir, "proxy.config")
	if err := os.WriteFile(include, []byte("[remote \"origin\"]\nproxy = http://proxy.invalid\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, dir, "config", "include.path", include)
	cmd := gitLabCommand()
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{dir, "--host", "https://gitlab.example", "--owner", "alex"})
	if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "remote.<name>.proxy") {
		t.Fatalf("expected registration to reject the included proxy setting, got %v", err)
	}
}

func TestPollSelectsRegisteredGitLab(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	ctx, home, dir := t.Context(), t.TempDir(), testCheckout(t)
	t.Setenv("BATONIC_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	pollCtx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	var scanned atomic.Bool
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Private-Token") != "fixture-coder" || r.Method != "GET" {
			t.Error("unexpected token or write")
		}
		var body string
		switch r.URL.Path {
		case "/api/v4/projects/team/sub/demo":
			body = `{"id":41,"path_with_namespace":"team/sub/demo","http_url_to_repo":"http://` + r.Host + `/team/sub/demo.git","default_branch":"main","permissions":{"project_access":{"access_level":30}}}`
		case "/api/v4/projects/team/sub/demo/repository/branches/main":
			body = `{"protected":true,"can_push":false,"developers_can_merge":false}`
		case "/api/v4/user":
			body = `{"id":2,"name":"alex Batonic Coder","username":"project_41_bot_2","email":"bot@example.org","state":"active"}`
		case "/api/v4/users":
			if r.URL.Query().Get("humans") == "true" {
				body = `[{"id":1,"username":"alex","state":"active"}]`
			} else {
				body = `[{"id":2,"username":"project_41_bot_2"}]`
			}
		case "/api/v4/personal_access_tokens/self":
			body = `{"user_id":2,"active":true,"scopes":["api","write_repository"]}`
		case "/api/v4/projects/41/issues":
			scanned.Store(true)
			stop()
			body = "[]"
		case "/api/v4/projects/41/issues/42":
			body = `{"id":100,"iid":42,"project_id":41,"state":"closed"}`
		default:
			t.Error("unexpected GitLab endpoint")
		}
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	testGit(t, dir, "remote", "set-url", "origin", server.URL+"/team/sub/demo.git")
	root, _, err := checkoutRoot(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	p := store.GitLabProject{Path: root, Version: "test", ProjectID: 41, OwnerID: 1, AuthorName: "Alex Tester", AuthorEmail: "alex@example.test",
		Project:  gitlab.Project{Host: server.URL, Repository: "team/sub/demo", Owner: "alex", AllowHTTP: true},
		Coder:    gitlab.Bot{ID: 2, Username: "project_41_bot_2", Name: "alex Batonic Coder", Email: "bot@example.org"},
		Reviewer: gitlab.Bot{ID: 3, Username: "project_41_bot_3", Name: "alex Batonic Reviewer", Email: "review@example.org"}}
	db, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.RegisterGitLab(ctx, p, ""); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if err := p.Token("Coder").Set("fixture-coder"); err != nil {
		t.Fatal(err)
	}
	// This skipped issue requires tool discovery but no agent process.
	bin := t.TempDir()
	for _, name := range []string{"glab", "codex-acp"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out, diag bytes.Buffer
	args := []string{"project", "poll", dir, "--issue", "42"}
	if err := Execute(ctx, args, "test", &out, &diag); err != nil || !strings.Contains(out.String(), "#42 Skipped") || !strings.Contains(diag.String(), "cleartext") {
		t.Fatal(err, out.String(), diag.String())
	}
	if err := Execute(ctx, []string{"project", "enable", dir}, "test", &out, &diag); err != nil {
		t.Fatal(err)
	}
	if err := Execute(pollCtx, []string{"daemon"}, "test", &out, &diag); err != nil || !scanned.Load() {
		t.Fatal(err, diag.String())
	}
	calls.Store(0)
	testGit(t, dir, "remote", "set-url", "--push", "origin", server.URL+"/team/other.git")
	if err := Execute(ctx, args, "test", &out, &diag); err == nil || calls.Load() != 0 {
		t.Fatal("accepted changed GitLab push remote")
	}
}

func TestGitLabPersonalCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX glab fixture")
	}
	home, dir, bin := t.TempDir(), testCheckout(t), t.TempDir()
	t.Setenv("BATONIC_HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GITLAB_TOKEN", "ambient")
	var actor atomic.Int64
	actor.Store(10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" || r.Method != "GET" {
			t.Error("unexpected credential or write")
		}
		switch r.URL.Path {
		case "/api/v4/projects/team/demo":
			_, _ = fmt.Fprintf(w, `{"id":41,"path_with_namespace":"team/demo","http_url_to_repo":"http://%s/team/demo.git","default_branch":"main","permissions":{"project_access":{"access_level":30}}}`, r.Host)
		case "/api/v4/user":
			_, _ = fmt.Fprintf(w, `{"id":%d,"state":"active","username":"alex","email":"alex@example.org"}`, actor.Load())
		case "/api/v4/users":
			_, _ = fmt.Fprintf(w, `[{"id":%d,"username":"alex"}]`, actor.Load())
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer srv.Close()
	testGit(t, dir, "remote", "set-url", "origin", srv.URL+"/team/demo.git")
	fake := filepath.Join(bin, "glab")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n[ -z \"$GITLAB_TOKEN\" ] && [ \"$*\" = 'config get token --host "+strings.TrimPrefix(srv.URL, "http://")+"' ] && echo fixture-token\n"), 0700); err != nil {
		t.Fatal(err)
	}
	run := func(flags ...string) error {
		cmd := newProjectCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"register", dir, "--host", srv.URL}, flags...))
		err := cmd.ExecuteContext(t.Context())
		if strings.Contains(out.String(), "fixture-token") {
			t.Fatal("leaked token")
		}
		return err
	}
	if run() == nil {
		t.Fatal("implicit HTTP")
	}
	if e := run("--allow-http"); e != nil {
		t.Fatal(e)
	}
	if e := run("--allow-http"); e != nil {
		t.Fatal(e)
	}
	actor.Add(1)
	if run("--allow-http") == nil {
		t.Fatal("account drift")
	}
	if e := os.Remove(fake); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(fake, []byte("#!/bin/sh\nexit 1\n"), 0700); e != nil {
		t.Fatal(e)
	}
	if run("--allow-http") == nil {
		t.Fatal("credential fallback")
	}
}

func TestSingleGitLabToken(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	ctx := t.Context()
	db, e := store.Open(ctx, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = db.Close() }()
	c := checkout{t.TempDir(), "team/demo", "Alex", "alex@example.org"}
	p := gitlab.Project{Host: "https://gitlab.com", Repository: c.repository, Owner: "alex"}
	check := func(p gitlab.Project, _ context.Context, role, token string) (gitlab.Binding, []string, error) {
		if role != "Coder" || token != "fixture" {
			t.Fatal("unexpected role")
		}
		return gitlab.Binding{Project: p, ProjectID: 4, OwnerID: 1, Role: role, Bot: gitlab.Bot{ID: 2, Username: "project_4_bot_2", Name: "alex Batonic Coder", Email: "bot@example.org"}}, nil, nil
	}
	if _, e = registerGitLabMode(ctx, db, c, p, strings.NewReader("fixture\n"), io.Discard, check, store.SingleBot); e != nil {
		t.Fatal(e)
	}
	saved, e := db.FindGitLab(ctx, c.path)
	if e != nil || saved.Identity != store.SingleBot || saved.Reviewer.ID != 0 {
		t.Fatal(saved, e)
	}
	if _, e = registerGitLabMode(ctx, db, c, p, strings.NewReader("fixture\nextra\n"), io.Discard, check, store.SingleBot); e == nil {
		t.Fatal("extra token")
	}
}
