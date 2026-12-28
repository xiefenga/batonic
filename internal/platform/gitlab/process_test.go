package gitlab

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"

	"github.com/xiefenga/batonic/internal/credential"
)

func TestGitLabProcesses(t *testing.T) {
	for _, role := range []string{"Coder", "Reviewer"} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			b := Binding{Project: Project{Host: "https://gitlab.example.org", Repository: "team/sub/demo", Owner: "alex"}, Role: role, Bot: Bot{2, "project_41_bot_" + role, "alex Batonic " + role, "bot@example.org"}}
			token := "secret-" + b.Bot.Username
			p, err := b.environment(token, "Alex", "alex@example.org", append(os.Environ(), "GITLAB_TOKEN=personal-secret", "GIT_CONFIG_COUNT=10", "GLAB_TOKEN=personal-secret", "SSH_AUTH_SOCK=personal-secret", "GIT_AUTHOR_NAME=personal-secret"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := p.Close(); err != nil {
					t.Error(err)
				}
			}()
			if strings.Contains(strings.Join(p.Env, "\n"), "personal-secret") || strings.Contains(fmt.Sprintf("%#v %v", p, p), "secret") {
				t.Fatal("credential leak")
			}
			git := func(input string, args ...string) (string, error) {
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = dir
				cmd.Env = p.Env
				// Under Batonic the outer Git helper also needs its dispatch settings.
				if tools := os.Getenv("BATONIC_TOOLS"); tools != "" && filepath.Dir(cmd.Path) == tools {
					cmd.Env = append(p.Env, "BATONIC_GIT="+os.Getenv("BATONIC_GIT"), "GH_HOST=github.com", "GH_REPO=fixture/test", "BATONIC_AUTH_KEY=fixture")
				}
				cmd.Stdin = strings.NewReader(input)
				out, e := cmd.Output()
				return strings.TrimSpace(string(out)), e
			}
			if _, err := git("", "init", "-q"); err != nil {
				t.Fatal(err)
			}
			if _, err := git("", "config", "credential.helper", "!echo password=personal-secret"); err != nil {
				t.Fatal(err)
			}
			repo := b.Host + "/" + b.Repository
			for _, scope := range []string{b.Host + "/", repo, repo + ".git", repo + ".git/"} {
				for key, value := range map[string]string{"extraHeader": "Authorization: Bearer personal-secret", "followRedirects": "true"} {
					if _, err := git("", "config", "http."+scope+"."+key, value); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, remote := range []string{repo, repo + "/", repo + ".git", repo + ".git/"} {
				for key, want := range map[string]string{"extraHeader": "", "followRedirects": "false"} {
					got, err := git("", "config", "--get-urlmatch", "http."+key, remote)
					if err != nil || got != want {
						t.Errorf("unsafe effective HTTP %s for %s: %v", key, remote, err)
					}
				}
			}
			for _, url := range []string{b.Host + "/" + b.Repository + ".git", b.Host + "/team/other", "https://other.example.org/team/sub/demo", "https://personal@gitlab.example.org/team/sub/demo"} {
				out, err := git("url="+url+"\n\n", "credential", "fill")
				if url == b.Host+"/"+b.Repository+".git" {
					if err != nil || !strings.Contains(out, "password="+token) || !strings.Contains(out, "username="+b.Bot.Username) {
						t.Fatalf("credential mismatch: %v", err)
					}
				} else if err == nil || out != "" {
					t.Fatal("unexpected credential fallback")
				}
			}
			_, err = git("", "commit", "--allow-empty", "-qm", "test")
			if role == "Reviewer" {
				if err == nil {
					t.Fatal("Reviewer inherited commit attribution")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := git("", "log", "-1", "--format=%an <%ae> %cn <%ce>")
			if err != nil || got != "Alex <alex@example.org> alex Batonic Coder <bot@example.org>" {
				t.Fatalf("wrong attribution: %s %v", got, err)
			}
		})
	}
}

func TestStartRequiresBoundCredential(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	b := Binding{Project: Project{Host: "https://gitlab.example.org", Repository: "team/sub/demo", Owner: "alex"}, ProjectID: 41, OwnerID: 1, Role: "Coder", Bot: Bot{ID: 2}}
	key := credential.GitLabToken{Host: b.Host, ProjectID: 41, OwnerID: 1, BotID: 2, Role: "Coder", Version: "test"}
	if _, err := b.Start(t.Context(), key, "Alex", "alex@example.org", os.Environ()); err == nil {
		t.Fatal("accepted missing token")
	}
	key.Role = "Reviewer"
	if err := key.Set("reviewer-secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Start(t.Context(), key, "Alex", "alex@example.org", os.Environ()); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("wrong role or unsafe error")
	}
}
