package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCodexReviewPolicy(t *testing.T) {
	home := t.TempDir()
	for _, entry := range []string{"CODEX_CONFIG={}", "INITIAL_AGENT_MODE=agent-full-access", "CODEX_HOME=other"} {
		c := Command{Path: "codex-acp", Role: Reviewer, Env: []string{entry}}
		if !errors.Is(c.ApplyCodexDefaults(home), ErrOptions) {
			t.Fatal("accepted conflicting review environment")
		}
	}
	for range 2 {
		c := Command{Path: "codex-acp", Role: Reviewer}
		if err := c.ApplyCodexDefaults(home); err != nil || c.Options["mode"] != reviewMode {
			t.Fatal("cannot reuse review home")
		}
	}
	path := filepath.Join(home, "codex-review", "config.toml")
	if err := os.WriteFile(path, []byte("unexpected"), 0600); err != nil {
		t.Fatal(err)
	}
	c := Command{Path: "codex-acp", Role: Reviewer}
	if !errors.Is(c.ApplyCodexDefaults(home), ErrOptions) {
		t.Fatal("accepted changed review profile")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "unexpected" {
		t.Fatal("overwrote existing config")
	}
}

func TestCodexSessionModes(t *testing.T) {
	for _, role := range []Role{Coder, Reviewer} {
		t.Run(string(role), func(t *testing.T) {
			dir := helperCommand(t, "").Dir
			c := Command{Role: role, Path: "codex-acp"}
			if err := c.ApplyCodexDefaults(t.TempDir()); err != nil {
				t.Fatal(err)
			}
			start := func(peer string) *Server {
				return startSessionServer(t, dir, peer, "A", role, func(cmd *Command) {
					cmd.Options = c.Options
					cmd.Env = append(cmd.Env, "TEST_ACP_MODE="+c.Options["mode"])
				})
			}
			s := start("codex")
			ref, err := s.Open(t.Context(), nil, record)
			if err != nil || ref.Options["mode"] != c.Options["mode"] {
				t.Fatalf("fresh: %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			restored := start("codex")
			if _, err := restored.Open(t.Context(), &ref, record); err != nil {
				t.Fatal(err)
			}
			if err := restored.Close(); err != nil {
				t.Fatal(err)
			}
			for _, saved := range []*Reference{nil, &ref} {
				unsupported := start("options")
				if _, err := unsupported.Open(t.Context(), saved, record); !errors.Is(err, ErrOptions) {
					t.Fatalf("unsupported mode: %v", err)
				}
				if _, err := unsupported.Prompt(t.Context(), "blocked"); err == nil {
					t.Fatal("prompted with unsupported mode")
				}
			}
		})
	}
}

func TestConcurrentReviewHome(t *testing.T) {
	home := t.TempDir()
	for range 8 {
		t.Run("start", func(t *testing.T) {
			t.Parallel()
			cmd := Command{Path: "codex-acp", Role: Reviewer}
			if err := cmd.ApplyCodexDefaults(home); err != nil {
				t.Fatal(err)
			}
		})
	}
}
