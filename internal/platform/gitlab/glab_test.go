package gitlab

import (
	"context"

	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"

	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentGlab(t *testing.T) {
	t.Run("http", func(t *testing.T) { testConcurrentGlab(t, true) })
	t.Run("https", func(t *testing.T) { testConcurrentGlab(t, false) })
}
func testConcurrentGlab(t *testing.T, cleartext bool) {
	exe, err := exec.LookPath("glab")
	if err != nil {
		t.Skip("install glab to run the GitLab CLI integration test")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	// Hold both requests open so a sequential run cannot pass. Identify each
	// process independently of the credential it sends.
	arrived := make(chan string, 2)
	release := make(chan struct{})
	newServer := httptest.NewTLSServer
	if cleartext {
		newServer = httptest.NewServer
	}
	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role := r.URL.Query().Get("role")
		if r.Method != "GET" || r.URL.Path != "/api/v4/user" || (role != "Coder" && role != "Reviewer") {
			t.Error("unexpected glab request", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		token := "synthetic-" + role
		private, auth := r.Header.Get("Private-Token"), r.Header.Get("Authorization")
		valid := private == token && auth == "" || private == "" && auth == "Bearer "+token
		if !valid {
			t.Error("glab sent the wrong credential for " + role)
		}
		select {
		case arrived <- role:
		case <-ctx.Done():
			return
		}
		select {
		case <-release:
		case <-ctx.Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"username":%q}`, role)
	}))
	defer server.Close()
	var processes sync.WaitGroup
	defer processes.Wait()
	defer close(release)
	host := server.Listener.Addr().String()
	personal := t.TempDir()
	cached := fmt.Sprintf("host: %s\nhosts:\n  %s:\n    token: personal-secret\n", host, host)
	if err := os.WriteFile(filepath.Join(personal, "config.yml"), []byte(cached), 0600); err != nil {
		t.Fatal(err)
	}
	base := append(os.Environ(), "HOME="+personal, "GLAB_CONFIG_DIR="+personal, "GITLAB_TOKEN=personal-secret", "GLAB_TOKEN=personal-secret", "GITLAB_HOST=personal.invalid")
	for _, role := range []string{"Coder", "Reviewer"} {
		b := Binding{Project: Project{Host: server.URL, AllowHTTP: cleartext, Repository: "team/demo"}, Role: role, Bot: Bot{Username: role, Name: "alex Batonic " + role, Email: "bot@example.org"}}
		p, err := b.environment(t.Context(), "synthetic-"+role, "Alex", "alex@example.org", base, server.Client().Transport)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := p.Close(); err != nil {
				t.Error(err)
			}
		})
		cmd := exec.CommandContext(ctx, exe, "api", "user?role="+role)
		cmd.Dir = t.TempDir()
		cmd.Env = p.Env
		processes.Go(func() {
			if err := cmd.Run(); err != nil {
				t.Errorf("%s glab failed: %v", role, err)
				cancel()
			}
		})
	}
	seen := map[string]bool{}
	for range 2 {
		select {
		case role := <-arrived:
			seen[role] = true
		case <-ctx.Done():
			t.Fatal("did not receive both concurrent glab requests")
		}
	}
	if len(seen) != 2 {
		t.Error("expected both roles")
	}
}

func TestGlabRefusesRedirects(t *testing.T) {
	exe, err := exec.LookPath("glab")
	if err != nil {
		t.Skip("install glab to test redirects")
	}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect reached a different origin")
	}))
	defer target.Close()
	for _, cleartext := range []bool{false, true} {
		newServer := httptest.NewTLSServer
		if cleartext {
			newServer = httptest.NewServer
		}
		var reached atomic.Bool
		source := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Private-Token") != "synthetic" {
				t.Error("wrong role token")
			}
			reached.Store(true)
			http.Redirect(w, r, target.URL+"/api/v4/user", http.StatusTemporaryRedirect)
		}))
		defer source.Close()
		b := Binding{Project: Project{Host: source.URL, AllowHTTP: cleartext, Repository: "team/demo"}, Role: "Reviewer"}
		p, err := b.environment(t.Context(), "synthetic", "", "", os.Environ(), source.Client().Transport)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), exe, "api", "user")
		cmd.Dir = t.TempDir()
		cmd.Env = p.Env
		err = cmd.Run()
		if e := p.Close(); e != nil {
			t.Fatal(e)
		}
		if err == nil || !reached.Load() {
			t.Fatal("expected glab to fail at the redirect")
		}
	}
}
