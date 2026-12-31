package ipc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"

	"github.com/xiefenga/batonic/internal/store"
)

type instruction struct {
	Home     [32]byte
	Target   store.MessageTarget
	ID, Body string
}

// Message queues one exact snapshot for CLI or dashboard callers. Keep the
// same receipt ID when checking an ambiguous request. Never resend on error.
func (e Endpoint) Message(ctx context.Context, home string, target store.MessageTarget, id, body string) error {
	if !store.ValidMessage(body) {
		return errProtocol
	}
	data, err := json.Marshal(instruction{sha256.Sum256([]byte(home)), target, id, body})
	if err != nil {
		return err
	}
	_, err = e.exchange(ctx, "message "+string(data), "message")
	return err
}

// SetMessage binds authenticated requests to this daemon's home.
func (s *Server) SetMessage(home string, queue func(context.Context, store.MessageTarget, string, string) error) {
	s.message = func(ctx context.Context, data []byte) bool {
		var m instruction
		if json.Unmarshal(data, &m) != nil || m.Home != sha256.Sum256([]byte(home)) {
			return false
		}
		canonical, err := json.Marshal(m)
		return err == nil && bytes.Equal(data, canonical) && queue(ctx, m.Target, m.ID, m.Body) == nil
	}
}
