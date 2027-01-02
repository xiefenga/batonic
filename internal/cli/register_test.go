package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/zalando/go-keyring"

	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
)

func TestRegisterUsage(t *testing.T) {
	for _, arg := range []string{"--help", "--coder-app secret", "--unknown-secret", "extra-secret", "--reviewer-app 0", "--coder-app 3 --reviewer-app 3"} {
		cmd := newProjectCommand()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		cmd.SetArgs(append([]string{"register", "."}, strings.Fields(arg)...))
		err := cmd.ExecuteContext(t.Context())
		if arg == "--help" {
			if err != nil || !strings.Contains(buf.String(), "--coder-app") {
				t.Fatalf("help failed %v %s", err, buf.String())
			}
		} else {
			var re *registrationError
			if !errors.As(err, &re) || strings.Contains(err.Error()+buf.String(), "secret") {
				t.Fatalf("unsafe usage error: %v", err)
			}
		}
	}
}

func TestProjectRegistration(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	dir := testCheckout(t)
	home := t.TempDir()
	t.Setenv("BATONIC_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("github:\n  username: alex\n"), 0600); err != nil {
		t.Fatal(err)
	}
	created := 0
	scenario := "pending"
	owner := int64(1)
	interrupted, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := registrationServices{
		lookupPath: func(name string) (string, error) { return name, nil },
		owner: func(_ context.Context, login string) (int64, error) {
			if login != "alex" {
				t.Fatal("wrong owner")
			}
			return owner, nil
		},
		create: func(ctx context.Context, r github.Registration, show func(string) error, save func(context.Context, github.App, []byte) error) (github.App, error) {
			created++
			if r.Public {
				t.Fatal("unexpected public App")
			}
			if err := show("http://127.0.0.1:1234/register"); err != nil {
				t.Fatal(err)
			}
			app := github.App{AppID: 2, Role: r.Role, OwnerID: r.OwnerID, Host: "github.com"}
			if r.Role == github.Reviewer {
				app.AppID = 3
			}
			return app, save(ctx, app, []byte("synthetic-secret"))
		},
		lookup: func(_ context.Context, ownerID, appID int64, role github.Role, pem []byte) (github.App, error) {
			if string(pem) != "synthetic-secret" {
				t.Fatal("missing key")
			}
			slug := "test-" + strings.ToLower(string(role))
			return github.App{Host: "github.com", OwnerID: ownerID, AppID: appID, BotID: appID + 10, Role: role, Slug: slug, BotLogin: slug + "[bot]"}, nil
		},
		verify: func(_ context.Context, app github.App, _ []byte, repo string) (github.Binding, []string, error) {
			if repo != "alex/demo" {
				t.Fatal("wrong repository")
			}
			b := github.Binding{Host: app.Host, OwnerID: app.OwnerID, Role: app.Role, AppID: app.AppID, BotID: app.BotID, InstallationID: app.AppID + 20, RepositoryID: 44}
			if app.Role == github.Reviewer {
				switch scenario {
				case "cancel":
					cancel()
				case "pending":
					return github.Binding{}, nil, github.ErrInstallationPending
				case "mismatch":
					b.RepositoryID = 77
				case "error":
					return github.Binding{}, nil, errors.New("synthetic-secret")
				}
			}
			return b, []string{"Human-only merges unverified."}, nil
		},
	}
	fresh := func() *cobra.Command { return projectCommand(s) }
	run := func(ctx context.Context, flags ...string) (string, string, error) {
		t.Helper()
		cmd := fresh()
		var out, guide bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&guide)
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		cmd.SetArgs(append([]string{"register", dir}, flags...))
		err := cmd.ExecuteContext(ctx)
		if strings.Contains(fmt.Sprint(err)+out.String()+guide.String(), "synthetic-secret") {
			t.Fatal("secret leak")
		}
		return out.String(), guide.String(), err
	}
	path, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	find := func() (store.Project, error) {
		db, err := store.Open(t.Context(), home)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		return db.Find(t.Context(), path)
	}
	out, guide, err := run(t.Context(), "--identity", "dual-bot")
	if err == nil || out != "" || !strings.Contains(guide, "--coder-app 2") || !strings.Contains(guide, "--reviewer-app 3") || !strings.Contains(guide, "/installations/new") {
		t.Fatal("missing recovery instructions")
	}
	flags := []string{"--coder-app", "2", "--reviewer-app", "3"}
	for _, scenario = range []string{"error", "mismatch"} {
		if _, _, err := run(t.Context(), flags...); err == nil {
			t.Fatal("accepted invalid installation")
		}
	}
	scenario = "cancel"
	if _, _, err := run(interrupted, flags...); err == nil {
		t.Fatal("interrupted registration")
	}
	if _, err := find(); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("partially saved registration")
	}
	scenario = "success"
	for _, args := range [][]string{flags, nil} {
		out, guide, err := run(t.Context(), args...)
		if err != nil || !strings.Contains(out, "project 1 (alex/demo)") || !strings.Contains(guide, "Human-only") || created != 2 {
			t.Fatalf("registration failed: %q %q %v", out, guide, err)
		}
	}
	p, err := find()
	if err != nil || p.OwnerID != 1 || p.RepositoryID != 44 || p.Coder.AppID != 2 || p.Reviewer.AppID != 3 || p.AuthorEmail != "alex@example.test" {
		t.Fatal("missing verified identities")
	}
	t.Run("single-bot", func(t *testing.T) {
		t.Setenv("BATONIC_HOME", t.TempDir())
		for _, args := range [][]string{{"--identity", "single-bot", "--owner", "alex", "--coder-app", "2"}, nil} {
			if _, guide, e := run(t.Context(), args...); e != nil || !strings.Contains(guide, "local review") || created != 2 {
				t.Fatal(guide, e)
			}
		}
		if _, _, e := run(t.Context(), "--reviewer-app", "3"); e == nil {
			t.Fatal("unexpected Reviewer")
		}
	})
	owner = 42
	if _, _, err := run(t.Context()); err == nil {
		t.Fatal("unexpected owner change accepted")
	}
	if _, _, err := run(t.Context(), "--coder-app", "9"); err == nil {
		t.Fatal("unexpected App change accepted")
	}
}

func TestDefaultPersonalRegistration(t *testing.T) {
	dir, home := testCheckout(t), t.TempDir()
	t.Setenv("BATONIC_HOME", home)
	actor := int64(10)
	s := registrationServices{personal: func(_ context.Context, repo string) (github.Binding, string, error) {
		if repo != "alex/demo" {
			t.Fatal(repo)
		}
		return github.Binding{Personal: true, Host: "github.com", Role: github.Coder, OwnerID: actor, BotID: actor, RepositoryID: 20}, "alex", nil
	}}
	run := func(flags ...string) error {
		cmd := projectCommand(s)
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs(append([]string{"register", dir}, flags...))
		err := cmd.ExecuteContext(t.Context())
		if err == nil && (!strings.Contains(buf.String(), "alex (ID 10)") || !strings.Contains(buf.String(), "local review")) {
			t.Fatal(buf.String())
		}
		return err
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if err := run("--identity", "personal"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--identity", "single-bot"}, {"--identity", "dual-bot"}, {"--identity", "personal", "--coder-app", "3"}, {"--identity", "other"}, {"--reviewer-app", "8"}} {
		if run(args...) == nil {
			t.Fatal(args)
		}
	}
	actor++
	if run() == nil {
		t.Fatal("login drift")
	}
}
