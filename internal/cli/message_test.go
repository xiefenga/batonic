package cli

import (
	"context"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func TestMessageStdin(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	home := t.TempDir()
	t.Setenv("BATONIC_HOME", home)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	db, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	project, err := db.Register(ctx, offlineProject(root))
	if err != nil {
		t.Fatal(err)
	}
	if err = db.SetEnabled(ctx, root, true); err != nil {
		t.Fatal(err)
	}
	task, _, err := db.Claim(ctx, project, 42)
	if err != nil {
		t.Fatal(err)
	}
	task, err = db.Begin(ctx, task, "codex", t.TempDir(), strings.Repeat("a", 40), "main")
	if err != nil {
		t.Fatal(err)
	}
	task, err = db.SaveSession(ctx, task, "private-session", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.StartTurn(ctx, task); err != nil {
		t.Fatal(err)
	}
	previous := controlEndpoint
	controlEndpoint = ipc.Isolated(rand.Uint64())
	defer func() { controlEndpoint = previous }()
	server, err := controlEndpoint.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server.SetMessage(home, db.QueueMessage)
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, cancel, db, 1) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	run := func(body string, args ...string) (string, error) {
		var out strings.Builder
		cmd := newRoot("test", &out, &out) //nolint:contextcheck // ExecuteContext supplies the context to Cobra handlers.
		cmd.SetIn(strings.NewReader(body))
		cmd.SetArgs(append([]string{"task", "message", "42"}, args...))
		err := cmd.ExecuteContext(ctx)
		if strings.Contains(out.String(), "sensitive") || strings.Contains(out.String(), "private-session") {
			t.Fatal("leaked content")
		}
		return out.String(), err
	}
	for _, bad := range []string{" ", "sensitive\x00", strings.Repeat("x", store.MessageLimit+1)} {
		if _, err := run(bad, "--stdin"); err == nil {
			t.Fatal("accepted invalid input")
		}
	}
	out, err := run("sensitive\ncontext", "--stdin")
	if err != nil || !strings.Contains(out, "for Coder") {
		t.Fatal(out, err)
	}
	if state, err := run("", "--status", strings.Fields(out)[1]); err != nil || state != "queued\n" {
		t.Fatal(state, err)
	}
	if _, err := run("", "sensitive"); err == nil {
		t.Fatal("accepted duplicate")
	}
}
