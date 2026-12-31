package ipc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/xiefenga/batonic/internal/store"
)

// Message uses a separate frame so text can never be echoed by Response.Command.
type Message struct {
	Target      store.Recipient
	Instruction store.Instruction
}

// SendMessage submits one snapshot. On transport failure reconcile by ID.
func (e Endpoint) SendMessage(ctx context.Context, home string, m Message) error {
	if !m.Instruction.Valid() {
		return errProtocol
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c, err := e.dial(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	payload, err := json.Marshal(m)
	if err != nil {
		return err
	}
	frame := append([]byte(messagePrefix(home)), payload...)
	if _, err = c.Write(append(frame, '\n')); err != nil {
		return err
	}
	reply, err := readLine(c, 64)
	if err != nil {
		return err
	}
	if string(reply) == "refused" {
		return ErrRefused
	}
	if string(reply) != "queued "+m.Instruction.ID {
		return errProtocol
	}
	return nil
}

func messagePrefix(home string) string { return "message " + controlsCommand(home) + " " }

func messagesCommand(home string) string {
	return fmt.Sprintf("messages %x", sha256.Sum256([]byte(home)))
}

// SupportsMessages checks for a home-bound queue without transmitting context.
func (e Endpoint) SupportsMessages(ctx context.Context, home string) bool {
	_, err := e.Call(ctx, messagesCommand(home))
	return err == nil
}

// SetMessage binds the daemon's private queue to its authenticated endpoint.
func (s *Server) SetMessage(home string, apply func(context.Context, Message) error) {
	s.messagesCommand = messagesCommand(home)
	s.message = func(ctx context.Context, line []byte) string {
		payload, ok := bytes.CutPrefix(line, []byte(messagePrefix(home)))
		var m Message
		if !ok || json.Unmarshal(payload, &m) != nil || !m.Instruction.Valid() {
			return "refused"
		}
		canonical, err := json.Marshal(m)
		if err != nil || !bytes.Equal(canonical, payload) || apply(ctx, m) != nil {
			return "refused"
		}
		return "queued " + m.Instruction.ID
	}
}
