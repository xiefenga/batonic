package ipc

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
)

// Control names one immutable task snapshot in the caller's Batonic home.
type Control struct {
	Action                        string
	Project, Issue, Task, Version int64
}

// ParseControl accepts only canonical, positive decimal identifiers.
func ParseControl(action, key string) (Control, error) {
	c := Control{Action: action}
	switch action {
	case "pause", "resume", "cancel", "retry":
	default:
		return Control{}, errProtocol
	}
	if _, err := fmt.Sscanf(key, "%d.%d.%d.%d", &c.Project, &c.Issue, &c.Task, &c.Version); err != nil || c.Project <= 0 || c.Issue <= 0 || c.Task <= 0 || c.Version <= 0 || c.key() != key {
		return Control{}, errProtocol
	}
	return c, nil
}

func (c Control) key() string {
	return fmt.Sprintf("%d.%d.%d.%d", c.Project, c.Issue, c.Task, c.Version)
}
func (c Control) command(home string) string {
	return fmt.Sprintf("%s %s %x", c.Action, c.key(), sha256.Sum256([]byte(home)))
}

func parseCommand(cmd string) (Control, bool) {
	fields := strings.Split(cmd, " ")
	if len(fields) != 3 || len(fields[2]) != 64 || strings.Trim(fields[2], "0123456789abcdef") != "" {
		return Control{}, false
	}
	c, err := ParseControl(fields[0], fields[1])
	return c, err == nil
}

// Apply sends a single request. Failure never falls back to an offline write.
func (e Endpoint) Apply(ctx context.Context, home string, c Control) error {
	_, err := e.Call(ctx, c.command(home))
	return err
}

// SetControl installs the handler before Serve. Bind requests to the same
// home without accepting paths or returning local diagnostics over IPC.
func (s *Server) SetControl(home string, apply func(context.Context, Control) error) {
	s.control = func(ctx context.Context, cmd string) bool {
		c, ok := parseCommand(cmd)
		return ok && c.Action != "retry" && c.command(home) == cmd && apply(ctx, c) == nil
	}
}

func reloadCommand(home string) string {
	return fmt.Sprintf("reload %x", sha256.Sum256([]byte(home)))
}

func isReload(cmd string) bool {
	digest, ok := strings.CutPrefix(cmd, "reload ")
	return ok && len(digest) == 64 && strings.Trim(digest, "0123456789abcdef") == ""
}

// Reload requests one validated replacement from the daemon for this home.
func (e Endpoint) Reload(ctx context.Context, home string) (bool, error) {
	r, err := e.Call(ctx, reloadCommand(home))
	return r.Reloaded, err
}

// SetReload binds reload to this daemon's home before Serve.
func (s *Server) SetReload(home string, apply func(context.Context) bool) {
	s.reloadCommand = reloadCommand(home)
	s.reload = apply
}

// RetryResult describes admission only. No local or remote diagnostics cross IPC.
type RetryResult struct{ Step, Outcome string }

func (r RetryResult) valid() bool {
	switch r.Outcome {
	case "accepted", "already queued":
		switch r.Step {
		case "retry-coding", "retry-review", "retry-repair", "resume-session", "resume-coding", "resume-review", "verify", "check":
			return true
		}
	case "stale", "paused", "cancelled", "disabled", "busy", "unsupported", "configuration", "review missing":
		return r.Step == ""
	}
	return false
}

// Retry requests recovery of one exact snapshot from the running daemon.
func (e Endpoint) Retry(ctx context.Context, home string, c Control) (RetryResult, error) {
	if c.Action != "retry" {
		return RetryResult{}, errProtocol
	}
	r, err := e.Call(ctx, c.command(home))
	if err != nil {
		return RetryResult{}, err
	}
	return *r.Retry, nil
}

// SetRetry binds retry admission to the daemon's home before Serve.
func (s *Server) SetRetry(home string, apply func(context.Context, Control) RetryResult) {
	s.retry = func(ctx context.Context, cmd string) *RetryResult {
		c, ok := parseCommand(cmd)
		if !ok || c.Action != "retry" || c.command(home) != cmd {
			return nil
		}
		r := apply(ctx, c)
		return &r
	}
}
