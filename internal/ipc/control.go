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
	case "pause", "resume", "cancel":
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
		return ok && c.command(home) == cmd && apply(ctx, c) == nil
	}
}
