package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

type waitingInput struct {
	*io.PipeReader
	started chan struct{}
}

func (p waitingInput) Read(b []byte) (int, error) {
	close(p.started)
	return p.PipeReader.Read(b)
}

func TestMessageStdin(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	home := t.TempDir()
	t.Setenv("BATONIC_HOME", home)
	t.Chdir(testCheckout(t))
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
	sub := filepath.Join(path, "sub")
	if err = os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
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
	t.Run("cancel with open pipe", func(t *testing.T) {
		read, write := io.Pipe()
		defer func() { _ = write.Close() }()
		defer func() { _ = read.Close() }()
		blocked, interrupt := context.WithCancel(t.Context())
		defer interrupt()
		cmd := messageCommand()
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs([]string{"148", "--stdin"})
		started := make(chan struct{})
		cmd.SetIn(waitingInput{read, started})
		result := make(chan error, 1)
		go func() { result <- cmd.ExecuteContext(blocked) }()
		// Cancel only once recipient resolution has succeeded and the
		// command is reading the empty pipe. Keep the writer open.
		select {
		case <-started:
		case err := <-result:
			t.Fatal("command returned before reading stdin", err)
		case <-time.After(5 * time.Second):
			t.Fatal("command did not reach stdin")
		}
		interrupt()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatal("expected cancellation", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("command still waiting for EOF after cancellation")
		}
	})
	if !controlEndpoint.SupportsMessages(ctx, home) || controlEndpoint.SupportsMessages(ctx, home+"-other") {
		t.Error("wrong message capability")
	}
	lock, err := acquirePollingLock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	var status bytes.Buffer
	if err := Execute(ctx, []string{"task", "show", "148"}, "dev", &status, io.Discard); err != nil || !strings.Contains(status.String(), "message") {
		t.Error(status.String(), err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("execution:\n  max_turns: 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	status.Reset()
	if err := Execute(ctx, []string{"task", "show", "148"}, "dev", &status, io.Discard); err != nil || strings.Contains(status.String(), "message") {
		t.Error("message advertised at turn limit", status.String(), err)
	}
	if err := os.Remove(filepath.Join(home, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	var out bytes.Buffer
	root := newRoot("dev", &out, &out)
	root.SetArgs([]string{"task", "message", "148", "--stdin", "--project", sub})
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
