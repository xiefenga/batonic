package gitlab

import (
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestConcurrentGlab(t *testing.T) {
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
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	host := strings.TrimPrefix(server.URL, "https://")
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	personal := t.TempDir()
	cached := fmt.Sprintf("host: %s\nhosts:\n  %s:\n    token: personal-secret\n", host, host)
	if err := os.WriteFile(filepath.Join(personal, "config.yml"), []byte(cached), 0600); err != nil {
		t.Fatal(err)
	}
	base := append(os.Environ(), "HOME="+personal, "GLAB_CONFIG_DIR="+personal, "GITLAB_TOKEN=personal-secret", "GLAB_TOKEN=personal-secret", "GITLAB_HOST=personal.invalid")
	for _, role := range []string{"Coder", "Reviewer"} {
		b := Binding{Project: Project{Host: server.URL, Repository: "team/demo"}, Role: role, Bot: Bot{Username: role, Name: "alex Batonic " + role, Email: "bot@example.org"}}
		p, err := b.environment("synthetic-"+role, "Alex", "alex@example.org", base)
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
		cmd.Env = append(p.Env, "GLAB_CA_CERT="+ca, "GLAB_CHECK_UPDATE=false", "GLAB_SEND_TELEMETRY=0")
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
