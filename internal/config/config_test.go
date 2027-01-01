package config

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, home, path, text string) string {
	t.Helper()
	name := filepath.Join(home, path, "config.yaml")
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BATONIC_HOME", home)
	if got, err := Home(); err != nil || got != home {
		t.Fatalf("home=%q err=%v", got, err)
	}
	t.Chdir(t.TempDir())
	write(t, ".", ".batonic", "agents: {codex: {command: untrusted}}")
	base, err := Load(home, 1)
	if err != nil || base.Agents["codex"].Command != "codex-acp" || len(base.Sources) != 0 {
		t.Fatalf("defaults: %v", err)
	}
	global := write(t, home, "", `
scheduler: {max_concurrent_runs: 7, poll_interval: 1m}
workspace: {root: "trees here"}
agents:
  claude:
    command: claude-agent-acp
    args: [--stdio]
    config_options: {mode: default}
github: {username: alex, trigger: {labels: [one,two]}}
review: {agent: claude, session: resume}
`)
	local := write(t, home, "projects/1", `
review: {session: fresh}
github: {trigger: {labels: [only]}}
scheduler: {poll_interval: 2m}
`)
	s, err := Load(home, 1)
	if err != nil {
		t.Fatal(err)
	}
	if s.Scheduler.Global != 7 || s.Scheduler.Poll != 2*time.Minute || s.Review.Agent != "claude" || s.Review.Session != "fresh" || s.Workspace.Root != filepath.Join(home, "trees here") || !slices.Equal(s.GitHub.Trigger.Labels, []string{"only"}) || s.GitHub.Username != "alex" {
		t.Fatal("incorrect precedence")
	}
	if s.Sources["review.agent"] != global || s.Sources["review.session"] != local {
		t.Fatal("incorrect sources")
	}
	other, err := Load(home, 2)
	if err != nil || other.Review.Session != "resume" || len(other.GitHub.Trigger.Labels) != 2 {
		t.Fatal("settings crossed projects")
	}
}

func TestInvalidSettings(t *testing.T) {
	for _, path := range []string{"", "projects/1"} {
		cases := []string{"bogus: sensitive", "prompts: {coding: sensitive}", "review: {agent: missing}", "scheduler: {poll_interval: -1s}", "execution: {max_turns: 0}", "repair: {max_rounds: -1}", "ci: {mode: sensitive}", "coding: {agent: null}", "ci: {timeout: sensitive}", "ci: {mode: auto, mode: required}", "review: {session: later}", "github: {trigger: {labels: []}}", "{}\n---\n{}"}
		if path != "" {
			cases = append(cases, "agents: {codex: {command: sensitive}}", "logging: {level: debug}", "workspace: {root: sensitive}", "scheduler: {max_concurrent_runs: 7}", "github: {username: sensitive}", "gitlab: {instances: {}}", "agents: &x {}\nreview: *x")
		}
		for i, input := range cases {
			t.Run(path+"/"+strconv.Itoa(i), func(t *testing.T) {
				home := t.TempDir()
				write(t, home, path, input)
				if _, err := Load(home, 1); err == nil || strings.Contains(err.Error(), "sensitive") {
					t.Fatalf("expected safe rejection, got %v", err)
				}
			})
		}
	}
}

func TestArchitectureExamples(t *testing.T) {
	for _, lang := range []string{"", "zh"} {
		doc, err := os.ReadFile(filepath.Join("..", "..", "docs", lang, "architecture.md"))
		if err != nil {
			t.Fatal(err)
		}
		examples := strings.Split(strings.ReplaceAll(string(doc), "\r\n", "\n"), "```yaml\n")
		if len(examples) != 3 {
			t.Fatal("expected global and local examples")
		}
		home := t.TempDir()
		for i, path := range []string{"", "projects/1"} {
			body, _, _ := strings.Cut(examples[i+1], "```")
			write(t, home, path, body)
		}
		s, err := Load(home, 1)
		if err != nil || s.Review.Agent != "claude" || s.CI.Mode != "required" {
			t.Fatalf("example %q: %v", lang, err)
		}
	}
}

func TestMergeMode(t *testing.T) {
	home := t.TempDir()
	t.Chdir(t.TempDir())
	write(t, ".", ".batonic", "merge: {mode: confirm}")
	check := func(id int64, mode, source string) Settings {
		t.Helper()
		s, err := Load(home, id)
		if err != nil || s.Merge.Mode != mode || s.Sources["merge.mode"] != source {
			t.Fatalf("project %d: mode %q source %q error %v", id, s.Merge.Mode, s.Sources["merge.mode"], err)
		}
		return s
	}
	check(1, "manual", "")
	local := write(t, home, "projects/1", "merge: {mode: confirm}")
	check(1, "confirm", local)
	check(2, "manual", "")
	global := write(t, home, "", "merge: {mode: confirm}")
	check(0, "confirm", global)
	check(2, "confirm", global)
	before := check(1, "confirm", local)
	write(t, home, "projects/1", "merge: {mode: manual}")
	check(1, "manual", local)
	if before.Current(home, 1) {
		t.Fatal("revoked confirmation policy remained current")
	}
	for _, path := range []string{"projects/1", ""} {
		write(t, home, path, "merge: {mode: unknown}")
		if _, err := Load(home, 1); err == nil || !strings.Contains(err.Error(), filepath.Join(home, path, "config.yaml")) {
			t.Fatalf("expected invalid merge mode in %q, got %v", path, err)
		}
	}
}
