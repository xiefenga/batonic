// Package agent runs local ACP servers for coding and review.
package agent

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// ErrNotStarted means Start failed before creating an ACP process.
var ErrNotStarted = errors.New("ACP process not started")

// ErrInitializationStopped means initialization failed after launch and
// the supervisor confirmed the process tree was empty before returning.
var ErrInitializationStopped = errors.New("ACP initialization stopped and process tree reaped")

// ErrTerminationUnconfirmed means a descendant may still be running after cleanup.
var ErrTerminationUnconfirmed = errors.New("cannot confirm ACP process tree termination")

// Command specifies a server executable, its arguments, the managed working
// directory and the complete child environment. A nil Env means no inheritance.
type Command struct {
	// LocalReview captures bounded result text only for an independent local Reviewer.
	LocalReview bool
	RecordTree  func(string) error
	Agent       string // Local registration name used for session continuity.
	Role        Role
	Path        string
	Args        []string
	Dir         string
	Env         []string
	Options     map[string]string // Required effective session settings.
	MaxTurns    int               // Zero selects the default limit of ten prompts.
}

// Server owns one process tree and ACP connection. Call Close before replacing it.
type Server struct {
	conn       *acp.Connection
	caps       acp.AgentCapabilities
	binding    Reference
	session    sessionState
	options    map[string]string
	maxTurns   int
	stop       context.CancelFunc
	done       chan struct{}
	cleanupErr error
}

// Start negotiates ACP v1. The context bounds both initialization and the
// server's lifetime. A failed start waits for cleanup before returning.
func Start(ctx context.Context, command Command) (*Server, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(ErrNotStarted, err)
	}
	if command.Path == "" || !filepath.IsAbs(command.Dir) {
		return nil, errors.Join(ErrNotStarted, errors.New("specify an ACP executable and absolute working directory"))
	}
	if command.MaxTurns < 0 {
		return nil, errors.Join(ErrNotStarted, errors.New("negative ACP turn limit"))
	}
	if command.MaxTurns == 0 {
		command.MaxTurns = 10
	}
	cmd := exec.CommandContext(ctx, command.Path, command.Args...)
	cmd.Cancel = nil // The supervisor cancels the whole tree instead of just its leader.
	cmd.Dir = command.Dir
	cmd.Env = append([]string{}, command.Env...)
	// Use OS pipes rather than Cmd's copy goroutines. Wait must observe the
	// leader's exit even if descendants still have inherited descriptors.
	// Leaving Stderr nil directs untrusted diagnostics to the null device.
	input, writer, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(ErrNotStarted, errors.New("cannot open ACP input"))
	}
	reader, output, err := os.Pipe()
	if err != nil {
		_ = writer.Close()
		_ = input.Close()
		return nil, errors.Join(ErrNotStarted, errors.New("cannot open ACP output"))
	}
	cmd.Stdin, cmd.Stdout = input, output

	// Install the discard logger before starting the process. SDK parse
	// diagnostics may include entire frames, including invalid first lines.
	lifetime, stop := context.WithCancel(ctx)
	s := &Server{
		session: sessionState{capture: command.LocalReview && command.Role == Reviewer}, options: maps.Clone(command.Options), maxTurns: command.MaxTurns,
		binding: Reference{Agent: command.Agent, Role: command.Role, Workspace: command.Dir},
		done:    make(chan struct{}), stop: stop,
	}
	s.conn = acp.NewConnection(s.handle, writer, reader)
	s.conn.SetLogger(slog.New(slog.DiscardHandler))
	tree, key, err := startOwnedTree(cmd)
	// Close parent copies now so a quiet or short-lived peer signals EOF.
	_ = input.Close()
	_ = output.Close()
	if err != nil {
		stop()
		_ = writer.Close()
		_ = reader.Close()
		failure := errors.New("cannot start ACP server; check executable and working directory")
		// Windows job assignment may fail after creating a suspended process.
		if cmd.Process == nil {
			return nil, errors.Join(ErrNotStarted, failure)
		}
		return nil, failure
	}
	go s.supervise(lifetime, cmd, tree, reader, writer)

	if command.RecordTree != nil && command.RecordTree(key) != nil {
		return nil, s.stopInitialization(errors.New("cannot record process ownership"))
	}
	response, err := acp.SendRequest[acp.InitializeResponse](s.conn, lifetime, acp.AgentMethodInitialize, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	if err != nil || ctx.Err() != nil {
		cause := ctx.Err()
		if cause == nil {
			cause = errors.New("ACP initialization failed")
		}
		return nil, s.stopInitialization(cause)
	}
	if response.ProtocolVersion != acp.ProtocolVersionNumber {
		return nil, s.stopInitialization(errors.New("server does not support ACP v1"))
	}
	s.caps = response.AgentCapabilities
	return s, nil
}

func (s *Server) stopInitialization(cause error) error {
	if err := s.Close(); err != nil {
		return errors.Join(cause, err)
	}
	return errors.Join(cause, ErrInitializationStopped)
}

// Capabilities reports the negotiated ACP capabilities.
func (s *Server) Capabilities() acp.AgentCapabilities { return s.caps }

// Done closes after cancellation, disconnection or process exit and cleanup.
func (s *Server) Done() <-chan struct{} { return s.done }

// Close stops the tree and waits for the server to exit. A cleanup error means
// the caller cannot safely start a replacement writer.
func (s *Server) Close() error {
	s.stop()
	<-s.done
	return s.cleanupErr
}

func (s *Server) supervise(ctx context.Context, cmd *exec.Cmd, tree processTree, reader, writer *os.File) {
	defer close(s.done)
	defer s.stop()
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	select {
	case <-ctx.Done():
		s.interrupt(ctx)
	case <-s.conn.Done():
	case <-exited:
	}
	// A server may exit before its children. Always stop the entire group.
	if err := tree.kill(); err != nil {
		_ = cmd.Process.Kill()
	}
	<-exited
	_ = reader.Close()
	_ = writer.Close()
	<-s.conn.Done()
	defer tree.release()
	if !tree.waitEmpty() {
		s.cleanupErr = ErrTerminationUnconfirmed
	}
}

func (tree processTree) waitEmpty() bool {
	deadline := time.Now().Add(2 * time.Second)
	for {
		empty, err := tree.empty()
		// A terminating process group can briefly report an error while
		// descendants are being reaped. Only positive confirmation is safe.
		if err == nil && empty {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}
