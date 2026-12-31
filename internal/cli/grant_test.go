package cli

import (
	"context"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func TestConfirmGrant(t *testing.T) {
	task := store.TaskStatus{Host: "host", Repository: "org/repo", Issue: 42, PullRequest: 7, RepairRounds: 3, GitLab: true}
	for _, input := range []string{"Y\n", "n\n", "\x1b\n", "\n", "Y", "yes\n"} {
		var out strings.Builder
		cmd := grantCommand()
		cmd.SetIn(strings.NewReader(input))
		cmd.SetOut(&out)
		got, err := confirmGrant(cmd, task)
		if err != nil || got != (input == "Y\n") {
			t.Fatalf("%q: %t %v", input, got, err)
		}
		for _, want := range []string{"host/org/repo #42", "MR !7", "used 3", "round 4"} {
			if !strings.Contains(out.String(), want) {
				t.Fatal(out.String())
			}
		}
	}
}

func TestDashboardGrantDecision(t *testing.T) {
	old := controlEndpoint
	controlEndpoint = ipc.Isolated(rand.Uint64())
	defer func() { controlEndpoint = old }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server, err := controlEndpoint.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("c", 64)
	server.SetRepairPreview("home", func(context.Context, ipc.Control) (string, error) { return digest, nil })
	var confirmations atomic.Int32
	server.SetControl("home", func(_ context.Context, c ipc.Control) error {
		if c.Action != "grant-repair" || c.Snapshot != digest || c.Version != 12 {
			t.Error("wrong confirmation")
		}
		confirmations.Add(1)
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, cancel, nil, 1) }()
	task := store.TaskStatus{ProjectID: 1, ID: 7, Issue: 42, Version: 12, Host: "host", Repository: "org/repo", PullRequest: 8, RepairRounds: 3}
	for _, key := range []rune{27, 'n', 'Y'} {
		screen := &testScreen{key: key}
		if err := dashboardGrant(ctx, screen, "home", task); err != nil || !strings.Contains(screen.String(), "PR #8") || !strings.Contains(screen.String(), "round 4") {
			t.Fatal(screen.String(), err)
		}
		if (confirmations.Load() == 1) != (key == 'Y') {
			t.Fatal("unexpected confirmation", key)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
