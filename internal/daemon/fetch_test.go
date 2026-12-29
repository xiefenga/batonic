package daemon

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/store"
)

// Model the managed fetch helper waiting for a child that inherits its pipes.
// Killing the helper leaves the child able to write until the test closes stdin.
func TestFetchHelper(t *testing.T) {
	switch os.Args[len(os.Args)-1] {
	case "fetch-error":
		os.Exit(128)
	case "fetch-helper", "fetch-orphan":
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFetchHelper$", "--", "fetch-child")
		child.Stdin, child.Stdout = os.Stdin, os.Stdout
		if os.Args[len(os.Args)-1] == "fetch-orphan" {
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			os.Exit(128)
		}
		if err := child.Run(); err != nil {
			t.Fatal(err)
		}
	case "fetch-child":
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
}

func TestInterruptedFetchBlocksReplacement(t *testing.T) {
	t.Run("deadline", func(t *testing.T) { checkInterruptedFetch(t, false) })
	t.Run("independent_kill", func(t *testing.T) { checkInterruptedFetch(t, true) })
}

func checkInterruptedFetch(t *testing.T, killHelper bool) {
	d, c := acceptanceFixture(t, "main")
	input, send, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = send.Close(); _ = input.Close() }()
	recv, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = output.Close(); _ = recv.Close() }()

	starts := 0
	if !killHelper {
		d.cfg.Execution.Timeout = 3 * time.Second
	}
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		starts++
		_, err := d.workspaceEnv(ctx, task, "implement", task.Workspace, nil, func(string, string) error {
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFetchHelper$", "--", "fetch-helper")
			cmd.Env = []string{}
			cmd.Stdin, cmd.Stdout = input, output
			if !killHelper {
				return cmd.Run()
			}
			if err := cmd.Start(); err != nil {
				return err
			}
			_ = input.Close()
			_ = output.Close()
			// Wait for a round trip through the child before killing only its parent.
			_, writeErr := send.Write([]byte("a"))
			var ack [1]byte
			_, readErr := io.ReadFull(recv, ack[:])
			killErr := cmd.Process.Kill()
			waitErr := cmd.Wait()
			var exit *exec.ExitError
			if writeErr != nil || readErr != nil || ack[0] != 'a' || killErr != nil || ctx.Err() != nil || !errors.As(waitErr, &exit) {
				t.Errorf("expected a killed helper with a live context: %v %v %v %v %v", writeErr, readErr, killErr, waitErr, ctx.Err())
			}
			return waitErr
		})
		return nil, err
	}
	s := newScheduler(1)
	out, err := s.pass(t.Context(), d, 42, Resume{})
	_ = input.Close()
	_ = output.Close()
	if err != nil || len(out) != 1 {
		t.Fatal(out, err)
	}
	if out[0].Reason != terminationUnconfirmed {
		t.Fatal(out)
	}
	retry := failedStartup(t, d.home, terminationUnconfirmed)
	if _, err := s.pass(t.Context(), d, 42, retry); !errors.Is(err, agent.ErrTerminationUnconfirmed) {
		t.Fatal(err)
	}
	d.db = c.observer
	rejectStartup(t, d, retry)
	if starts != 1 {
		t.Fatal("replacement launched")
	}
	// Probe after both refusals. A reply proves its child survived.
	if _, err = send.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	_ = send.Close()
	reply, err := io.ReadAll(recv)
	if err != nil || string(reply) != "x" {
		t.Fatal("expected a surviving fetch child", err)
	}
}

// The helper exits with the same status as a completed Git failure, but a
// child still holds the input pipe. The supervisor must check the whole tree.
func TestFetchExitWithLiveChild(t *testing.T) {
	input, send, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = send.Close(); _ = input.Close() }()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFetchHelper$", "--", "fetch-orphan")
	cmd.Env = []string{}
	cmd.Stdin = input
	err = agent.RunFetch(cmd)
	if !errors.Is(err, agent.ErrTerminationUnconfirmed) || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 128 {
		t.Fatal(cmd.ProcessState, err)
	}
}
