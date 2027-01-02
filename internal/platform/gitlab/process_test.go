package gitlab

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zalando/go-keyring"

	"github.com/xiefenga/batonic/internal/credential"
	"github.com/xiefenga/batonic/internal/workspace"
)

func TestGitLabProcesses(t *testing.T) {
	for _, role := range []string{"Coder", "Reviewer", "Personal"} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			b := Binding{Project: Project{Host: "https://gitlab.example.org", Repository: "team/sub/demo", Owner: "alex"}, Role: role, Bot: Bot{2, "project_41_bot_" + role, "alex Batonic " + role, "bot@example.org"}}
			wantIdentity := "Alex <alex@example.org> alex Batonic Coder <bot@example.org>"
			if role == "Personal" {
				b.Personal = true
				b.Role = "Coder"
				b.Bot = Bot{1, "alex", "alex", "owner@example.org"}
				wantIdentity = "Alex <alex@example.org> alex <owner@example.org>"
			}
			token := "secret-" + b.Bot.Username
			p, err := b.environment(t.Context(), token, "Alex", "alex@example.org", append(os.Environ(), "GITLAB_TOKEN=personal-secret", "GIT_CONFIG_COUNT=10", "GLAB_TOKEN=personal-secret", "SSH_AUTH_SOCK=personal-secret", "GIT_AUTHOR_NAME=personal-secret"), nil)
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
				cmd := roleGit(t, p, dir, input, args...)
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
				for key, value := range map[string]string{"extraHeader": "Authorization: Bearer personal-secret", "followRedirects": "true", "proxy": "http://personal.invalid", "sslVerify": "false"} {
					if _, err := git("", "config", "http."+scope+"."+key, value); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, remote := range []string{repo, repo + "/", repo + ".git", repo + ".git/"} {
				for key, want := range map[string]string{"extraHeader": "", "followRedirects": "false", "proxy": "", "sslVerify": "true"} {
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
			if err != nil || got != wantIdentity {
				t.Fatalf("wrong attribution: %s %v", got, err)
			}
		})
	}
}

func TestStartRequiresBoundCredential(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	b := Binding{Project: Project{Host: "https://gitlab.example.org", Repository: "team/sub/demo", Owner: "alex"}, ProjectID: 41, OwnerID: 1, Role: "Coder", Bot: Bot{ID: 2}}
	dir := gitConfigFixture(t)
	key := credential.GitLabToken{Host: b.Host, ProjectID: 41, OwnerID: 1, BotID: 2, Role: "Coder", Version: "test"}
	if _, err := b.Start(t.Context(), dir, key, "Alex", "alex@example.org", os.Environ()); err == nil {
		t.Fatal("accepted missing token")
	}
	key.Role = "Reviewer"
	if err := key.Set("reviewer-secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Start(t.Context(), dir, key, "Alex", "alex@example.org", os.Environ()); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("wrong role or unsafe error")
	}
}

func TestGitHTTPOrigin(t *testing.T) {
	var authenticated atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("Git followed redirect")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer target.Close()
	var redirect atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if user != "project_41_bot_a" || pass != "synthetic" || r.URL.Path != "/team/demo.git/info/refs" {
			t.Error("wrong Git credential or path")
		}
		authenticated.Add(1)
		if redirect.Load() {
			http.Redirect(w, r, target.URL+r.RequestURI, http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_, _ = fmt.Fprint(w, "001e# service=git-upload-pack\n00000000")
	}))
	defer server.Close()
	b := Binding{Project: Project{Host: server.URL, AllowHTTP: true, Repository: "team/demo"}, Role: "Reviewer", Bot: Bot{Username: "project_41_bot_a"}}
	p, err := b.environment(t.Context(), "synthetic", "", "", os.Environ(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	run := func(input string, args ...string) error {
		return roleGit(t, p, p.dir, input, args...).Run()
	}
	for _, host := range []string{target.URL, strings.Replace(server.URL, "http:", "https:", 1), strings.Replace(server.URL, "127.0.0.1", "localhost", 1)} {
		if run("url="+host+"/team/demo.git\n\n", "credential", "fill") == nil {
			t.Fatal("credential escaped origin")
		}
	}
	remote := server.URL + "/team/demo.git"
	if err := run("", "ls-remote", remote); err != nil || authenticated.Load() != 1 {
		t.Fatalf("Git HTTP authentication: %v, requests %d", err, authenticated.Load())
	}
	redirect.Store(true)
	if run("", "ls-remote", remote) == nil || authenticated.Load() != 2 {
		t.Fatal("Git redirect policy failed")
	}
}

func roleGit(t *testing.T, p *ProcessEnv, dir, input string, args ...string) *exec.Cmd {
	exe := "git"
	if tools := os.Getenv("BATONIC_TOOLS"); tools != "" {
		exe = filepath.Join(tools, "git")
	}
	cmd := exec.CommandContext(t.Context(), exe, args...)
	cmd.Dir = dir
	cmd.Env = p.Env
	// Under Batonic the outer Git helper also needs its dispatch settings.
	if tools := os.Getenv("BATONIC_TOOLS"); tools != "" && filepath.Dir(cmd.Path) == tools {
		cmd.Env = append(p.Env, "BATONIC_GIT="+os.Getenv("BATONIC_GIT"), "GH_HOST=github.com", "GH_REPO=fixture/test", "BATONIC_AUTH_KEY=fixture")
	}
	cmd.Stdin = strings.NewReader(input)
	return cmd
}

func gitConfigFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	exe := "git"
	if tools := os.Getenv("BATONIC_TOOLS"); tools != "" {
		exe = filepath.Join(tools, "git")
	}
	cmd := exec.CommandContext(t.Context(), exe, "init", "-q")
	cmd.Dir = dir
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ALLOW_PROTOCOL=")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRejectRemoteProxyBeforeRoleStartup(t *testing.T) {
	for _, remote := range []string{"origin", "team.mirror"} {
		t.Run(remote, func(t *testing.T) {
			dir := gitConfigFixture(t)
			path := filepath.Join(dir, ".git", "config")
			config := fmt.Sprintf("[remote %q]\n url = http://gitlab.example:8080/team/demo.git\n", remote)
			if err := os.WriteFile(path, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			if err := workspace.CheckRemoteProxies(t.Context(), dir); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(config+" ProXy = http://proxy.invalid:8080\n"), 0600); err != nil {
				t.Fatal(err)
			}
			b := Binding{Project: Project{Host: "http://gitlab.example:8080", AllowHTTP: true, Repository: "team/demo"}, Role: "Reviewer", ProjectID: 41, OwnerID: 1, Bot: Bot{ID: 2}}
			key := credential.GitLabToken{Host: b.Host, AllowHTTP: true, Role: b.Role, ProjectID: 41, OwnerID: 1, BotID: 2}
			if _, err := b.Start(t.Context(), dir, key, "", "", nil); err == nil || !strings.Contains(err.Error(), "remote.<name>.proxy") || strings.Contains(err.Error(), "proxy.invalid") {
				t.Fatalf("expected a redacted Git configuration error, got %v", err)
			}
		})
	}
}
