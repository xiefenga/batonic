package cli

import (
	"bytes"
	"context"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func TestMessageRedaction(t *testing.T) {
	t.Setenv("BATONIC_HOME", t.TempDir())
	secret := "private-instruction"
	for _, args := range [][]string{{"148", secret}, {"148", "--stdin"}, {"148", strings.Repeat(secret, 300)}, {"148", "--" + secret}, {"148", secret, "extra"}} {
		var output bytes.Buffer
		root := newRoot("dev", &output, &output)
		root.SetIn(strings.NewReader(secret))
		root.SetArgs(append([]string{"task", "message"}, args...))
		err := root.ExecuteContext(t.Context())
		if err == nil || strings.Contains(output.String(), secret) || strings.Contains(err.Error(), secret) {
			t.Fatal("unredacted rejection")
		}
	}
}

func TestMessageStdin(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	home := t.TempDir()
	t.Setenv("BATONIC_HOME", home)
	t.Chdir(t.TempDir())
	path, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	id, err := db.Register(ctx, offlineProject(path))
	if err != nil {
		t.Fatal(err)
	}
	if err = db.SetEnabled(ctx, path, true); err != nil {
		t.Fatal(err)
	}
	task, _, err := db.Claim(ctx, id, 148)
	if err != nil {
		t.Fatal(err)
	}
	task, err = db.Begin(ctx, task, "codex", t.TempDir(), strings.Repeat("a", 40), "main")
	if err != nil {
		t.Fatal(err)
	}
	task, err = db.SaveSession(ctx, task, "s", nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err = db.StartTurn(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	old := controlEndpoint
	controlEndpoint = ipc.Isolated(rand.Uint64())
	defer func() { controlEndpoint = old }()
	server, err := controlEndpoint.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const secret = "private context\n"
	server.SetMessage(home, func(_ context.Context, m ipc.Message) error {
		if m.Target != task.Recipient() || m.Instruction.Text != secret {
			t.Error("wrong message")
		}
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, cancel, db, 1) }()
	var out bytes.Buffer
	root := newRoot("dev", &out, &out)
	root.SetArgs([]string{"task", "message", "148", "--stdin"})
	root.SetIn(strings.NewReader(secret))
	err = root.ExecuteContext(ctx)
	cancel()
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if err != nil || !strings.Contains(out.String(), "for Coder") || strings.Contains(out.String(), secret) {
		t.Fatal("incorrect queue response", err)
	}
}
