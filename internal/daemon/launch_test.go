package daemon

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/config"
)

func TestRoleCommands(t *testing.T) {
	d := dispatcher{home: t.TempDir()}
	d.cfg.Coding.Model = "coding"
	d.cfg.Review.Model = "review"
	for _, tc := range []struct {
		command, purpose, mode, model string
		role                          agent.Role
	}{
		{"codex-acp", "implement", "agent-full-access", "coding", agent.Coder},
		{"codex-acp", "repair", "agent-full-access", "coding", agent.Coder},
		{"codex-acp", "review", "permission-profile:batonic-review", "review", agent.Reviewer},
		{"codex-acp-role", "implement", "", "coding", agent.Coder},
		{"claude-agent-acp", "review", "", "review", agent.Reviewer},
	} {
		t.Run(tc.command+"-"+tc.purpose, func(t *testing.T) {
			cfg := config.Agent{Command: tc.command, Options: map[string]string{"other": "keep"}}
			d.cfg.Agents = map[string]config.Agent{"codex": cfg}
			cmd, err := d.agentCommand("codex", tc.purpose, "work", []string{"TEST=value"})
			if err != nil || cmd.Path != tc.command || cmd.Role != tc.role || cmd.Options["mode"] != tc.mode || cmd.Options["model"] != tc.model || cmd.Options["other"] != "keep" || len(cfg.Options) != 1 {
				t.Fatalf("command: %+v %v", cmd, err)
			}
			if tc.mode == "" && len(cmd.Env) != 1 {
				t.Fatal("changed custom agent environment")
			}
		})
	}
	d.cfg.Agents = map[string]config.Agent{"codex": {Command: "codex-acp", Options: map[string]string{"mode": "agent-full-access"}}}
	if _, err := d.agentCommand("codex", "review", "work", nil); !errors.Is(err, agent.ErrOptions) {
		t.Fatal("accepted full access review")
	}
}

func TestGitLabCodexRepairHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	d := dispatcher{home: t.TempDir(), lab: &gitLabSource{}}
	d.cfg.Agents = map[string]config.Agent{"codex": {Command: "codex-acp"}}
	cmd, err := d.agentCommand("codex", "repair", "work", []string{"HOME=temporary"})
	if err != nil || len(cmd.Env) != 2 || cmd.Env[1] != "CODEX_HOME="+filepath.Join(home, ".codex") {
		t.Fatal("lost persistent Codex home")
	}
}
