package ipc

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/xiefenga/batonic/internal/store"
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

// ErrRefused means the daemon explicitly rejected the control.
var ErrRefused = errors.New("task control refused")

func controlsCommand(home string) string {
	return fmt.Sprintf("controls %x", sha256.Sum256([]byte(home)))
}

// SupportsControls probes the handler without sending a mutation or a path.
func (e Endpoint) SupportsControls(ctx context.Context, home string) bool {
	_, err := e.Call(ctx, controlsCommand(home))
	return err == nil
}

// Apply sends a single request. Failure never falls back to an offline write.
func (e Endpoint) Apply(ctx context.Context, home string, c Control) error {
	r, err := e.Call(ctx, c.command(home))
	if r.Refused {
		return ErrRefused
	}
	return err
}

// SetControl installs the handler before Serve. Bind requests to the same
// home without accepting paths or returning local diagnostics over IPC.
func (s *Server) SetControl(home string, apply func(context.Context, Control) error) {
	s.controlsCommand = controlsCommand(home)
	s.control = func(ctx context.Context, cmd string) error {
		c, ok := parseCommand(cmd)
		if !ok || c.command(home) != cmd {
			return ErrRefused
		}
		err := apply(ctx, c)
		if errors.Is(err, store.ErrStale) {
			return ErrRefused
		}
		return err
	}
}

func reloadCommand(home string) string {
	return fmt.Sprintf("reload %x", sha256.Sum256([]byte(home)))
}

func isReload(cmd string) bool {
	return hasDigest(cmd, "reload ")
}

func hasDigest(cmd, prefix string) bool {
	digest, ok := strings.CutPrefix(cmd, prefix)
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
