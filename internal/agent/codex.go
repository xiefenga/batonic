package agent

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

const reviewMode = "permission-profile:batonic-review"

// Codex ACP discovers named modes at app-server startup. A session-only
// CODEX_CONFIG cannot advertise a profile, and built-in read-only denies network.
const reviewConfig = `approval_policy = "never"
default_permissions = "batonic-review"

[permissions.batonic-review.filesystem]
":root" = "read"

[permissions.batonic-review.network]
enabled = true
`

// ApplyCodexDefaults selects permissions for the direct Codex adapter only.
// Custom launchers retain their own permission and session configuration.
func (c *Command) ApplyCodexDefaults(home string) error {
	if c.Path != "codex-acp" && c.Path != "codex-acp.exe" {
		return nil
	}
	mode := "agent-full-access"
	switch c.Role {
	case Reviewer:
		mode = reviewMode
	case Coder:
		if _, explicit := c.Options["mode"]; explicit {
			return nil
		}
	default:
		return ErrOptions
	}
	if v, ok := c.Options["mode"]; ok && v != mode {
		return ErrOptions
	}
	if c.Role == Reviewer {
		for _, entry := range c.Env {
			key, _, _ := strings.Cut(entry, "=")
			switch strings.ToUpper(key) {
			case "CODEX_HOME", "CODEX_CONFIG", "INITIAL_AGENT_MODE":
				return ErrOptions
			}
		}
		dir := filepath.Join(home, "codex-review")
		if err := prepareReviewHome(dir); err != nil {
			return err
		}
		// Pin the session layer too so project settings cannot select a
		// different profile or add writable roots to the review profile.
		c.Env = append(c.Env, "CODEX_HOME="+dir, `CODEX_CONFIG={"approval_policy":"never","permissions":{"batonic-review":{"filesystem":{":root":"read"},"network":{"enabled":true}}}}`)
	}
	c.Options = maps.Clone(c.Options)
	if c.Options == nil {
		c.Options = make(map[string]string)
	}
	c.Options["mode"] = mode
	return nil
}

func prepareReviewHome(dir string) error {
	if !filepath.IsAbs(dir) {
		return ErrOptions
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return ErrOptions
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return ErrOptions
	}
	path := filepath.Join(dir, "config.toml")
	// Concurrent first reviews must see either no file or a complete policy.
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		f, err := os.CreateTemp(dir, "review-*.toml")
		if err != nil {
			return ErrOptions
		}
		defer func() { _ = os.Remove(f.Name()) }()
		_, err = f.WriteString(reviewConfig)
		if closeErr := f.Close(); err != nil || closeErr != nil {
			return ErrOptions
		}
		if err := os.Link(f.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
			return ErrOptions
		}
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(reviewConfig)) {
		return ErrOptions
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != reviewConfig {
		return ErrOptions
	}
	return nil
}
