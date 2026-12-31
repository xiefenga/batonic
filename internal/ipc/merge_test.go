package ipc

import (
	"context"
	"math/rand/v2"
	"sync/atomic"
	"testing"
)

func TestMergeTickets(t *testing.T) {
	e := Isolated(rand.Uint64())
	target := MergeTarget{Project: 1, Issue: 2, Task: 3, Version: 4, Change: 5, Host: "github.com", Repository: "org/repo", Head: "abcdef", Target: "main"}
	var writes atomic.Int32
	start := func() func() {
		ctx, cancel := context.WithCancel(t.Context())
		s, err := e.Listen(ctx)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		s.SetMerge("home", func(_ context.Context, got MergeTarget) (MergeResult, MergeSubmit) {
			if got != target {
				t.Error("wrong preview")
			}
			return MergeResult{State: "ready", Checks: "passed", Method: "squash"}, func(context.Context) MergeResult {
				writes.Add(1)
				return MergeResult{State: "queued"}
			}
		})
		done := make(chan error, 1)
		go func() { done <- s.Serve(ctx, cancel, nil, 1) }()
		return func() { cancel(); joined(t, done) }
	}
	call := func(home string, m MergeTarget, ticket, want string) string {
		t.Helper()
		r, err := e.Merge(t.Context(), home, m, ticket)
		if err != nil || r.State != want {
			t.Fatalf("got %s %v, want %s", r.State, err, want)
		}
		return r.Ticket
	}
	stop := start()
	call("wrong", target, "", "refused")
	ticket := call("home", target, "", "ready")
	changed := target
	changed.Target = "release"
	call("home", changed, ticket, "refused")
	call("home", target, ticket, "refused")
	ticket = call("home", target, "", "ready")
	stop()
	stop = start()
	defer stop()
	call("home", target, ticket, "refused")
	ticket = call("home", target, "", "ready")
	call("home", target, ticket, "queued")
	call("home", target, ticket, "refused")
	if writes.Load() != 1 {
		t.Fatal("duplicate submission")
	}
}
