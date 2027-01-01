// Package config loads Batonic settings exclusively from the user's home.
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Agent describes a locally trusted ACP command.
type Agent struct {
	Command string
	Args    []string
	Env     map[string]string
	Options map[string]string `yaml:"config_options"`
}

// Role selects a registered agent and an optional model.
type Role struct {
	Agent string
	Model string
}

// Trigger selects labels for automatic implementation.
type Trigger struct {
	Labels []string
}

// Settings contains effective values. Sources maps dotted paths to file names.
// Fields without an entry use the built-in defaults.
type Settings struct {
	policy    [32]byte
	Sources   map[string]string `yaml:"-"`
	Agents    map[string]Agent
	Scheduler struct {
		Global  int           `yaml:"max_concurrent_runs"`
		Project int           `yaml:"max_concurrent_runs_per_project"`
		Poll    time.Duration `yaml:"poll_interval"`
	}
	Workspace struct{ Root, Cleanup string }
	GitHub    struct {
		Username string
		Trigger  Trigger
	}
	GitLab struct {
		Instances map[string]struct{ Host, Username string }
		Trigger   Trigger
	}
	Coding Role
	Review struct {
		Role    `yaml:",inline"`
		Session string
	}
	Repair struct {
		MaxRounds int `yaml:"max_rounds"`
	}
	Merge struct{ Mode, Method string }
	CI    struct {
		Mode    string
		Timeout time.Duration
	}
	Execution struct {
		Timeout       time.Duration
		MaxTurns      int           `yaml:"max_turns"`
		MaxRetries    int           `yaml:"max_retries"`
		RetryInterval time.Duration `yaml:"retry_interval"`
	}
	Logging struct{ Level, Retention string }
}

func defaults() Settings {
	var s Settings
	s.Sources = make(map[string]string)
	s.Scheduler.Global, s.Scheduler.Project, s.Scheduler.Poll = 4, 2, 30*time.Second
	s.Workspace.Root, s.Workspace.Cleanup = "workspaces", "on_merge"
	s.GitHub.Trigger.Labels = []string{"batonic::implement"}
	s.GitLab.Trigger.Labels = []string{"batonic::implement"}
	s.Agents = map[string]Agent{"codex": {Command: "codex-acp"}}
	s.Coding.Agent, s.Review.Agent, s.Review.Session = "codex", "codex", "resume"
	s.Repair.MaxRounds = 3
	s.Merge.Mode, s.Merge.Method = "manual", "squash"
	s.CI.Mode, s.CI.Timeout = "auto", 30*time.Minute
	s.Execution.Timeout, s.Execution.MaxTurns = time.Hour, 10
	s.Execution.MaxRetries, s.Execution.RetryInterval = 3, 30*time.Second
	s.Logging.Level, s.Logging.Retention = "info", "7d"
	return s
}

// Home returns the absolute user settings directory.
func Home() (string, error) {
	if home := os.Getenv("BATONIC_HOME"); home != "" {
		if !filepath.IsAbs(home) {
			return "", errors.New("set BATONIC_HOME to an absolute path")
		}
		return filepath.Clean(home), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("set BATONIC_HOME or configure a user home")
	}
	return filepath.Join(home, ".batonic"), nil
}

// Load applies global settings and the optional numeric project override.
// Project zero loads only global settings.
func Load(home string, project int64) (Settings, error) {
	if !filepath.IsAbs(home) || project < 0 {
		return Settings{}, errors.New("use an absolute home and a nonnegative project ID")
	}
	s := defaults()
	if err := s.apply(filepath.Join(home, "config.yaml"), false); err != nil {
		return Settings{}, err
	}
	return s.ForProject(home, project)
}

// SamePolicy compares loaded dispatch policy independently of polling limits.
func (s Settings) SamePolicy(other Settings) bool { return s.policy == other.policy }

// ForProject applies one local override to an immutable global snapshot.
func (s Settings) ForProject(home string, project int64) (Settings, error) {
	if project < 0 || !filepath.IsAbs(home) {
		return Settings{}, errors.New("invalid project or home")
	}
	if project > 0 {
		s.Sources = maps.Clone(s.Sources)
		name := filepath.Join(home, "projects", strconv.FormatInt(project, 10), "config.yaml")
		if err := s.apply(name, true); err != nil {
			return Settings{}, err
		}
	}
	if !filepath.IsAbs(s.Workspace.Root) {
		s.Workspace.Root = filepath.Join(home, s.Workspace.Root)
	}
	// Remember the file policy separately from per-run limits (for example
	// one-turn recovery). Scheduling and diagnostics can change independently.
	data, err := json.Marshal([]any{s.Agents, s.Workspace, s.GitHub, s.GitLab, s.Coding, s.Review, s.Repair, s.Merge, s.CI, s.Execution})
	if err != nil {
		return Settings{}, err
	}
	s.policy = sha256.Sum256(data)
	return s, nil
}

// Current rejects invalid or changed dispatch policy between observations.
func (s Settings) Current(home string, project int64) bool {
	current, err := Load(home, project)
	return err == nil && s.policy == current.policy
}

func (s *Settings) apply(path string, local bool) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check access to %s", path)
	}
	var doc yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	err = decoder.Decode(&doc)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil || doc.Content[0].Kind != yaml.MappingNode || !errors.Is(decoder.Decode(new(yaml.Node)), io.EOF) {
		return fmt.Errorf("use a single YAML mapping in %s", path)
	}
	if err := s.inspect(doc.Content[0], "", path, local); err != nil {
		return err
	}
	decoder = yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(s); err != nil {
		// YAML type errors can include the original value.
		return fmt.Errorf("check field names and types in %s", path)
	}
	if field := s.invalid(); field != "" {
		return fmt.Errorf("check %s in %s", field, path)
	}
	return nil
}

func projectField(path string) bool {
	switch path {
	case "scheduler.max_concurrent_runs_per_project", "scheduler.poll_interval", "workspace.cleanup",
		"github.trigger.labels", "gitlab.trigger.labels", "coding.agent", "coding.model",
		"review.agent", "review.model", "review.session", "repair.max_rounds", "merge.mode", "merge.method", "ci.mode", "ci.timeout",
		"execution.timeout", "execution.max_turns", "execution.max_retries", "execution.retry_interval":
		return true
	}
	return false
}

func (s *Settings) inspect(node *yaml.Node, prefix, path string, local bool) error {
	for i := 0; i < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		field := prefix + k.Value
		if k.Tag != "!!str" || strings.Contains(k.Value, ".") && local || v.Kind == yaml.AliasNode || v.Tag == "!!null" {
			return fmt.Errorf("use explicit settings in %s at line %d", path, k.Line)
		}
		if v.Kind == yaml.MappingNode && len(v.Content) > 0 {
			if err := s.inspect(v, field+".", path, local); err != nil {
				return err
			}
			continue
		}
		if local && !projectField(field) {
			return fmt.Errorf("setting not permitted in %s at line %d", path, k.Line)
		}
		if v.Kind == yaml.SequenceNode {
			for _, item := range v.Content {
				if item.Tag != "!!str" {
					return fmt.Errorf("use a list of strings in %s at line %d", path, k.Line)
				}
			}
		}
		s.Sources[field] = path
	}
	return nil
}

func (s Settings) invalid() string {
	if s.Scheduler.Global < 1 || s.Scheduler.Project < 1 || s.Scheduler.Poll <= 0 {
		return "scheduler limits"
	}
	if strings.TrimSpace(s.Workspace.Root) == "" || (s.Workspace.Cleanup != "on_merge" && s.Workspace.Cleanup != "never") {
		return "workspace"
	}
	for name, agent := range s.Agents {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(agent.Command) == "" {
			return "agents.command"
		}
	}
	if _, ok := s.Agents[s.Coding.Agent]; !ok {
		return "coding.agent"
	}
	if _, ok := s.Agents[s.Review.Agent]; !ok {
		return "review.agent"
	}
	for _, role := range []Role{s.Coding, s.Review.Role} {
		if model, ok := s.Agents[role.Agent].Options["model"]; ok && role.Model != "" && role.Model != model {
			return "model and config_options.model"
		}
	}
	if s.Review.Session != "resume" && s.Review.Session != "fresh" {
		return "review.session"
	}
	if s.Repair.MaxRounds < 0 {
		return "repair.max_rounds"
	}
	if s.Merge.Mode != "manual" && s.Merge.Mode != "confirm" && s.Merge.Mode != "auto" {
		return "merge.mode"
	}
	if s.Merge.Method != "squash" && s.Merge.Method != "merge" && s.Merge.Method != "rebase" {
		return "merge.method"
	}
	if s.CI.Timeout <= 0 || (s.CI.Mode != "auto" && s.CI.Mode != "required" && s.CI.Mode != "disabled") {
		return "ci"
	}
	if s.Execution.Timeout <= 0 || s.Execution.MaxTurns < 1 || s.Execution.MaxRetries < 0 || s.Execution.RetryInterval <= 0 {
		return "execution limits"
	}
	switch strings.ToLower(s.Logging.Level) {
	case "debug", "info", "warn", "error":
	default:
		return "logging.level"
	}
	days, err := strconv.Atoi(strings.TrimSuffix(s.Logging.Retention, "d"))
	if err != nil || days < 1 || !strings.HasSuffix(s.Logging.Retention, "d") {
		return "logging.retention"
	}
	for _, t := range []Trigger{s.GitHub.Trigger, s.GitLab.Trigger} {
		if len(t.Labels) == 0 {
			return "trigger.labels"
		}
		for _, label := range t.Labels {
			if strings.TrimSpace(label) == "" {
				return "trigger.labels"
			}
		}
	}
	return ""
}
