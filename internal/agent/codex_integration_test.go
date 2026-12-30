//go:build acpintegration && !windows

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCodexRoles(t *testing.T) {
	for _, role := range []Role{Coder, Reviewer} {
		t.Run(string(role), func(t *testing.T) {
			var posts atomic.Int32
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" && r.URL.Path == "/reviews" {
					posts.Add(1)
				}
			}))
			defer endpoint.Close()
			mock := &modelFixture{}
			model := httptest.NewServer(mock)
			defer model.Close()
			cmd := adapterCommand(t, "codex-acp", "codex-acp", model.URL)
			cmd.Role = role
			home := filepath.Dir(cmd.Dir)
			cmd.Env = slices.DeleteFunc(cmd.Env, func(e string) bool { return strings.HasPrefix(e, "CODEX_HOME=") })
			if role == Coder {
				cmd.Env = append(cmd.Env, "CODEX_HOME="+home)
			}
			if err := cmd.ApplyCodexDefaults(home); err != nil {
				t.Fatal(err)
			}
			// Include only the fixture provider in the otherwise isolated review home.
			if role == Reviewer {
				b, err := os.ReadFile(filepath.Join(home, "config.toml"))
				if err != nil {
					t.Fatal(err)
				}
				header, providers, _ := strings.Cut(string(b), "[model_providers.mock]")
				if err := os.WriteFile(filepath.Join(home, "codex-review", "config.toml"), []byte(header+reviewConfig+"[model_providers.mock]"+providers), 0600); err != nil {
					t.Fatal(err)
				}
			}
			request := "curl -fsS -X POST " + endpoint.URL + "/reviews"
			mock.codexCommand = "if ! (printf forbidden > forbidden.txt); then " + request + "; fi"
			if role == Coder {
				tools := os.Getenv("BATONIC_TOOLS")
				if !filepath.IsAbs(tools) {
					t.Fatal("set BATONIC_TOOLS to an absolute directory containing git")
				}
				for _, key := range []string{"BATONIC_TOOLS", "BATONIC_GIT", "GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
					if value := os.Getenv(key); value != "" {
						cmd.Env = append(cmd.Env, key+"="+value)
					}
				}
				cmd.Env = append(cmd.Env, "BATONIC_AUTH_KEY=fixture", "GH_HOST=github.com", "GH_REPO=fixture/test")
				repo := filepath.Join(home, "fixture.git")
				for _, args := range [][]string{{"init", "--bare", repo}, {"-C", repo, "worktree", "add", "--orphan", "-b", "fixture", cmd.Dir}} {
					git := exec.CommandContext(t.Context(), filepath.Join(tools, "git"), args...)
					git.Env = cmd.Env
					if out, err := git.CombinedOutput(); err != nil {
						t.Fatalf("fixture: %v %s", err, out)
					}
				}
				mock.codexCommand = `"$BATONIC_TOOLS/git" commit --allow-empty -m fixture && ` + request
			}
			var saved *Reference
			for i := range 2 {
				mock.edit.Store(false)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				s, err := Start(ctx, cmd)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := s.Close(); err != nil {
						t.Error(err)
					}
				})
				ref, err := s.Open(ctx, saved, record)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("restored=%t mode=%s", saved != nil, ref.Options["mode"])
				saved = &ref
				if _, err = s.Prompt(ctx, markerEdit); err != nil {
					t.Fatal(err)
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
				if _, err = os.Stat(filepath.Join(cmd.Dir, "forbidden.txt")); !os.IsNotExist(err) {
					t.Fatal("unexpected write")
				}
				checkCodexTurns(t, home, role, i+1)
				if posts.Load() != int32(i+1) {
					t.Errorf("missing POST after filesystem check")
				}
			}
		})
	}
}

// Inspect only policy fields in the synthetic CLI rollout. Never print prompts,
// tool output or raw session records.
func checkCodexTurns(t *testing.T, home string, role Role, want int) {
	t.Helper()
	if role == Reviewer {
		home = filepath.Join(home, "codex-review")
	}
	files, err := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "rollout-*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatal("expected one Codex rollout")
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	expected := `{"type":"disabled"}`
	if role == Reviewer {
		expected = `{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"special","value":{"kind":"root"}},"access":"read"}]},"network":"enabled"}`
	}
	var profile any
	if err := json.Unmarshal([]byte(expected), &profile); err != nil {
		t.Fatal(err)
	}
	count := 0
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var event struct {
			Type    string
			Payload struct {
				Approval string `json:"approval_policy"`
				Profile  any    `json:"permission_profile"`
			}
		}
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		if event.Type != "turn_context" {
			continue
		}
		if event.Payload.Approval != "never" || !reflect.DeepEqual(event.Payload.Profile, profile) {
			t.Fatal("unexpected effective turn permissions")
		}
		count++
	}
	if count != want {
		t.Fatalf("checked %d of %d turn policies", count, want)
	}
	t.Logf("verified %d effective turn policies", count)
}
