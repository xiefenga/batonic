package cli

import (
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/ipc"
)

func TestRetryRequiresDaemon(t *testing.T) {
	home := logTestHome(t)
	t.Setenv("BATONIC_HOME", home)
	previous := controlEndpoint
	controlEndpoint = ipc.Isolated(rand.Uint64())
	defer func() { controlEndpoint = previous }()
	run := func(key string, want string, ok bool) {
		t.Helper()
		var out, diag strings.Builder
		err := Execute(t.Context(), []string{"task", "retry", key}, "test", &out, &diag)
		if (err == nil) != ok || !strings.Contains(out.String()+diag.String(), want) {
			t.Fatal(out.String(), diag.String(), err)
		}
	}
	run("01.42.7.18", "exact control key", false)
	run("1.42.7.18", "Retry not confirmed", false)
	if _, err := os.Stat(filepath.Join(home, "batonic.db")); !os.IsNotExist(err) {
		t.Fatal("offline write", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server, err := controlEndpoint.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server.SetRetry(home, func(_ context.Context, c ipc.Control) ipc.RetryResult {
		if c.Version != 18 {
			return ipc.RetryResult{Outcome: "paused"}
		}
		return ipc.RetryResult{Step: "retry-review", Outcome: "accepted"}
	})
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, cancel, nil, 1) }()
	run("1.42.7.18", "retry-review accepted", true)
	run("1.42.7.19", "batonic task resume", false)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
