package ipc

import (
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/store"
)

func TestPrivateMessage(t *testing.T) {
	e := Isolated(rand.Uint64())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, err := e.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	m := Message{Target: store.Recipient{Role: "Reviewer"}, Instruction: store.Instruction{ID: strings.Repeat("a", 32), Text: strings.Repeat("\x01", store.MessageLimit)}}
	calls := 0
	s.SetMessage("home", func(_ context.Context, got Message) error {
		calls++
		if got != m {
			t.Error("wrong instruction")
		}
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, cancel, nil, 1) }()
	if err = e.SendMessage(ctx, "other", m); !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
	if err = e.SendMessage(ctx, "home", m); err != nil {
		t.Fatal(err)
	}
	cancel()
	joined(t, done)
	if calls != 1 {
		t.Fatal(calls)
	}
}
