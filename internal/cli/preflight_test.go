package cli

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/config"
)

func testGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	if err := cmd.Run(); err != nil {
		t.Fatalf("fixture Git command: %v", err)
	}
}

func testCheckout(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	testGit(t, dir, "init", "--quiet")
	testGit(t, dir, "config", "user.name", "Alex Tester")
	testGit(t, dir, "config", "user.email", "alex@example.test")
	testGit(t, dir, "remote", "add", "origin", "https://github.com/alex/demo.git")
	return dir
}

func TestCheckoutPreflight(t *testing.T) {
	dir := testCheckout(t)
	t.Setenv("GIT_AUTHOR_NAME", "override")
	t.Setenv("GIT_DIR", t.TempDir())
	got, err := inspectCheckout(t.Context(), dir)
	if err != nil || got.repository != "alex/demo" || got.name != "Alex Tester" || got.email != "alex@example.test" {
		t.Fatalf("checkout: %+v %v", got, err)
	}
}

func TestRemoteDetection(t *testing.T) {
	for _, url := range []string{"https://github.com/Team/demo", "ssh://git@github.com/Team/demo.git", "git@github.com:Team/demo.git"} {
		if githubRepo(url) != "Team/demo" {
			t.Errorf("did not recognize %q", url)
		}
	}
	for _, url := range []string{"https://token@github.com/user/repo", "https://github.com.evil.test/a/b", "git@github.com:user/..", "file:///repo", "https://github.com/user/name/sub", "https://github.com/user/name?token"} {
		if githubRepo(url) != "" {
			t.Error("accepted an unsafe remote")
		}
	}
	for _, args := range [][]string{
		{"remote", "add", "other", "git@github.com:alex/other.git"},
		{"remote", "set-url", "--push", "origin", "git@github.com:alex/other.git"},
		{"remote", "set-url", "origin", "https://private-token@github.com/alex/demo.git"},
		{"config", "user.email", ""},
	} {
		dir := testCheckout(t)
		testGit(t, dir, args...)
		if _, err := inspectCheckout(t.Context(), dir); err == nil || strings.Contains(err.Error(), "private-token") {
			t.Fatal("failed to reject invalid Git configuration safely")
		}
	}
}

func TestMissingTools(t *testing.T) {
	settings, err := config.Load(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	settings.Agents["other"] = config.Agent{Command: "review-acp"}
	settings.Review.Agent = "other"
	for _, missing := range []string{"gh", "codex-acp", "review-acp"} {
		err := checkTools(settings, func(name string) (string, error) {
			if name == missing {
				return "", errors.New("private-token")
			}
			return name, nil
		})
		if err == nil || strings.Contains(err.Error(), "private-token") {
			t.Fatalf("missing %s: %v", missing, err)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := inspectCheckout(t.Context(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "Install Git") {
		t.Fatalf("missing Git: %v", err)
	}
}
