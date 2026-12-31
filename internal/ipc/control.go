package ipc

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
)

// Control names one immutable task snapshot in the caller's Batonic home.
type Control struct {
	Action, Snapshot              string
	Project, Issue, Task, Version int64
}

// ParseControl accepts only canonical, positive decimal identifiers.
func ParseControl(action, key string) (Control, error) {
	c := Control{Action: action}
	switch action {
	case "pause", "resume", "cancel", "check-repair":
	case "grant-repair":
		var ok bool
		key, c.Snapshot, ok = strings.Cut(key, "@")
		if !ok || !validDigest(c.Snapshot) {
			return Control{}, errProtocol
		}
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
	key := c.key()
	if c.Snapshot != "" {
		key += "@" + c.Snapshot
	}
	return fmt.Sprintf("%s %s %x", c.Action, key, sha256.Sum256([]byte(home)))
}

func validDigest(s string) bool { return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == "" }

func parseCommand(cmd string) (Control, bool) {
	fields := strings.Split(cmd, " ")
	if len(fields) != 3 || !validDigest(fields[2]) {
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

// RepairPreview returns only the digest of the verified task and findings.
func (e Endpoint) RepairPreview(ctx context.Context, home string, c Control) (string, error) {
	if c.Action != "check-repair" {
		return "", errProtocol
	}
	r, err := e.Call(ctx, c.command(home))
	return r.Snapshot, err
}

// SetRepairPreview binds the read-only eligibility check to this home.
func (s *Server) SetRepairPreview(home string, check func(context.Context, Control) (string, error)) {
	s.preview = func(ctx context.Context, cmd string) string {
		c, ok := parseCommand(cmd)
		if !ok || c.Action != "check-repair" || c.command(home) != cmd {
			return ""
		}
		snapshot, err := check(ctx, c)
		if err != nil {
			return ""
		}
		return snapshot
	}
}
