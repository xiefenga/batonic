//go:build acpintegration

package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestAdapters uses installed ACP executables and a local model fixture. Do
// not import the user's model credentials, settings or previous sessions.
func TestAdapters(t *testing.T) {
	for _, name := range []string{"codex-acp", "claude-agent-acp", "pi-acp", "agy"} {
		t.Run(name, func(t *testing.T) {
			path, err := exec.LookPath(name)
			if err != nil {
				t.Skip("adapter not installed")
			}
			mock := &modelFixture{}
			httpServer := httptest.NewUnstartedServer(mock)
			t.Cleanup(httpServer.Close)
			cmd := adapterCommand(t, name, path, "http://"+httpServer.Listener.Addr().String())
			mock.dir = cmd.Dir
			httpServer.Start()
			start := func(t *testing.T, options ...map[string]string) *Server {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
				t.Cleanup(cancel)
				config := cmd
				if len(options) > 0 {
					config.Options = options[0]
				}
				s, err := Start(ctx, config)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := s.Close(); err != nil {
						t.Error(err)
					}
				})
				return s
			}
			run := func(t *testing.T, s *Server, saved *Reference, prompts ...string) Reference {
				t.Helper()
				ref, err := s.Open(t.Context(), saved, record)
				if err != nil {
					t.Fatal(err)
				}
				for _, text := range prompts {
					turn, err := s.Prompt(t.Context(), text)
					if err != nil || turn.StopReason != "end_turn" {
						t.Fatalf("prompt: %v, %v", turn, err)
					}
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				return ref
			}
			first := start(t)
			t.Logf("ACP v1 resume=%t load=%t", first.caps.SessionCapabilities.Resume != nil, first.caps.LoadSession)
			if name == "agy" {
				if _, err := first.Open(t.Context(), nil, record); !errors.Is(err, ErrAuthentication) {
					t.Fatalf("expected authentication to block session/new, got %v", err)
				}
				if mock.requests.Load() != 0 {
					t.Fatal("unexpected request before authentication")
				}
				t.Log("session/new requires authentication before contacting the local endpoint")
				return
			}
			a := run(t, first, nil, markerA, markerNext)
			b := run(t, start(t), nil, markerB)
			if a.ID == b.ID {
				t.Fatal("unrelated conversations have identical IDs")
			}
			t.Run("restore", func(t *testing.T) {
				run(t, start(t), &a, markerRestored)
				if !mock.restored.Load() {
					t.Fatal("model did not observe original exchange without distractor")
				}
			})
			t.Run("missing", func(t *testing.T) {
				missing := a
				missing.ID = "00000000-0000-4000-8000-000000000001"
				if _, err := start(t).Open(t.Context(), &missing, nil); err == nil {
					t.Fatal("adapter accepted unknown session")
				}
			})
			t.Run("conflict", func(t *testing.T) {
				// Simulate tightening the global requirements for a saved conversation.
				required := map[string]string{"codex-acp": "read-only", "claude-agent-acp": "default", "pi-acp": "unadvertised-test-value"}[name]
				if a.Options["mode"] == required {
					t.Fatal("fixture needs an incompatible mode")
				}
				s := start(t, map[string]string{"mode": required})
				if _, err := s.Open(t.Context(), &a, nil); !errors.Is(err, ErrOptions) {
					t.Fatalf("expected unverifiable option to block, got %v", err)
				}
			})
			for _, tc := range []struct{ marker, file string }{{markerEdit, "edit.txt"}, {markerShell, "terminal.txt"}} {
				t.Run(tc.file, func(t *testing.T) {
					s := start(t)
					ref, err := s.Open(t.Context(), nil, record)
					if err != nil {
						t.Fatal(err)
					}
					t.Logf("advertised mode %q", ref.Options["mode"])
					if tc.marker == markerEdit && name == "codex-acp" {
						if err := os.WriteFile(filepath.Join(cmd.Dir, tc.file), []byte("before"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					turn, err := s.Prompt(t.Context(), tc.marker)
					body, fileErr := os.ReadFile(filepath.Join(cmd.Dir, tc.file))
					if err != nil || fileErr != nil || strings.TrimSpace(string(body)) != "batonic" {
						t.Fatalf("tool failed: turn=%v err=%v fileErr=%v", turn, err, fileErr)
					}
				})
			}
			t.Run("approval", func(t *testing.T) {
				var options map[string]string
				switch name {
				case "codex-acp":
					options = map[string]string{"mode": "read-only"}
				case "claude-agent-acp":
					options = map[string]string{"mode": "default"}
				}
				s := start(t, options)
				if _, err := s.Open(t.Context(), nil, record); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Prompt(t.Context(), markerPermission); !errors.Is(err, ErrPermission) {
					t.Fatalf("expected permission block, got %v", err)
				}
				if _, err := os.Stat(filepath.Join(cmd.Dir, "permission.txt")); !os.IsNotExist(err) {
					t.Fatal("unexpected permission-test file")
				}
			})
			t.Run("interrupt", func(t *testing.T) {
				s := start(t)
				if _, err := s.Open(t.Context(), nil, record); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				mock.interrupt.Store(&cancel)
				if _, err := s.Prompt(ctx, markerInterrupt); !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation during generation, got %v", err)
				}
				select {
				case <-s.Done():
				default:
					t.Fatal("server not reaped")
				}
			})
		})
	}
}

func adapterCommand(t *testing.T, name, path, url string) Command {
	t.Helper()
	home := t.TempDir()
	wd := filepath.Join(home, "work")
	if err := os.Mkdir(wd, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(rel, body string) {
		full := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := Command{Path: path, Agent: name, Role: Coder, Dir: wd, Env: []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "USERPROFILE=" + home, "USER=test", "LANG=en_US.UTF-8", "TMPDIR=" + home + "/",
		"XDG_CONFIG_HOME=" + home + "/config", "XDG_DATA_HOME=" + home + "/data", "XDG_CACHE_HOME=" + home + "/cache", "XDG_STATE_HOME=" + home + "/state",
		"NO_PROXY=127.0.0.1,localhost", "HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1",
	}}
	switch name {
	case "codex-acp":
		codex, err := exec.LookPath("codex")
		if err != nil {
			t.Fatal("missing codex CLI")
		}
		cmd.Env = append(cmd.Env, "CODEX_HOME="+home, "CODEX_PATH="+codex, "OPENAI_API_KEY=mock", "CODEX_API_KEY=mock")
		write("config.toml", fmt.Sprintf(`model_provider="mock"
model="gpt-5.4"
[model_providers.mock]
name="mock"
base_url="%s/v1"
wire_api="responses"
env_key="OPENAI_API_KEY"
`, url))
	case "claude-agent-acp":
		cmd.Env = append(cmd.Env, "ANTHROPIC_BASE_URL="+url, "ANTHROPIC_API_KEY=mock", "CLAUDE_CONFIG_DIR="+home+"/claude", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
	case "pi-acp":
		cmd.Env = append(cmd.Env, "PI_SKIP_VERSION_CHECK=1")
		write(".pi/agent/models.json", fmt.Sprintf(`{"providers":{"localtest":{"baseUrl":"%s/v1","api":"openai-completions","apiKey":"mock","models":[{"id":"testmock","name":"testmock","contextWindow":64000,"maxTokens":8192}]}}}`, url))
		write(".pi/agent/settings.json", `{"defaultProvider":"localtest","defaultModel":"testmock"}`)
		// Pi maps extension confirmation dialogs to session/request_permission.
		write(".pi/agent/extensions/confirm.ts", fmt.Sprintf(`export default function(pi) {
  pi.on("before_agent_start", async (event, ctx) => {
    if (event.prompt === %q) await ctx.ui.confirm("Test", "Allow this action?")
  })
}`, markerPermission))
	case "agy":
		// Antigravity requires app and Gemini directories relative to HOME.
		cmd.Args = []string{"acp", "--process-per-session", "--disable-telemetry", "--app-data-dir", "app", "--gemini-dir", "gemini", "--cloud_code_endpoint", url}
	}
	return cmd
}
