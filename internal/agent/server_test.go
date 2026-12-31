package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func helperCommand(t *testing.T, mode string) Command {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/marker", nil, 0600); err != nil {
		t.Fatal(err)
	}
	return Command{Path: path, Args: []string{"-test.run=^TestACPHelper$", "--", mode}, Dir: dir, Env: []string{"BATONIC_TEST_SERVER=1"}}
}

type rpcMessage struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// TestACPHelper runs as an independent child process with no account access.
func TestACPHelper(t *testing.T) {
	if os.Getenv("BATONIC_TEST_SERVER") != "1" {
		return
	}
	if _, err := os.Stat("marker"); err != nil || os.Getenv("BATONIC_TEST_SECRET") != "" {
		os.Exit(1)
	}
	mode := os.Args[len(os.Args)-1]
	ctx := t.Context()
	if mode == "child" {
		var dialer net.Dialer
		c, err := dialer.DialContext(ctx, "tcp", os.Getenv("BATONIC_TEST_ADDRESS"))
		if err != nil {
			os.Exit(1)
		}
		_, _ = io.Copy(io.Discard, c)
		os.Exit(0)
	}
	scanner := bufio.NewScanner(os.Stdin)
	if !scanner.Scan() {
		os.Exit(1)
	}
	var msg rpcMessage
	var init struct{ ProtocolVersion int }
	if json.Unmarshal(scanner.Bytes(), &msg) != nil || msg.Method != "initialize" || json.Unmarshal(msg.Params, &init) != nil || init.ProtocolVersion != 1 {
		os.Exit(1)
	}
	switch mode {
	case "early-exit":
		_, _ = fmt.Fprintln(os.Stderr, "private-token")
		os.Exit(1)
	case "timeout":
		time.Sleep(time.Minute)
	case "error":
		fmt.Printf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32603,"message":"private-token"}}`+"\n", msg.ID)
	case "child-tree":
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestACPHelper$", "--", "child")
		cmd.Stdout = os.Stdout
		if err := cmd.Start(); err != nil {
			os.Exit(1)
		}
	case "incompatible":
		init.ProtocolVersion = 2
	case "noisy":
		_, _ = fmt.Fprint(os.Stderr, strings.Repeat("private-token", 1<<18))
		fmt.Println("private-token")
	}
	if strings.HasPrefix(mode, "session-") {
		serveSessions(ctx, scanner, mode, msg.ID)
		os.Exit(0)
	}
	if mode != "error" {
		fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":%d,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":{}}}}}`+"\n", msg.ID, init.ProtocolVersion)
	}
	if mode == "late-exit" {
		time.Sleep(100 * time.Millisecond)
		os.Exit(1)
	}
	for scanner.Scan() {
	}
	os.Exit(0)
}

func TestStartAndClose(t *testing.T) {
	t.Setenv("BATONIC_TEST_SECRET", "private-token")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s, err := Start(ctx, helperCommand(t, "noisy"))
	if err != nil {
		t.Fatal(err)
	}
	if !s.Capabilities().LoadSession || s.Capabilities().SessionCapabilities.Resume == nil {
		t.Error("missing capabilities")
	}
	for range 2 {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("Close returned before cleanup")
	}
}

func TestStartBeforeProcess(t *testing.T) {
	cmd := helperCommand(t, "noisy")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Start(ctx, cmd); !errors.Is(err, context.Canceled) || !errors.Is(err, ErrNotStarted) || errors.Is(err, ErrInitializationStopped) {
		t.Fatal(err)
	}
	cmd.Path = cmd.Dir + string(os.PathSeparator) + "missing-executable"
	if _, err := Start(t.Context(), cmd); !errors.Is(err, ErrNotStarted) || errors.Is(err, ErrInitializationStopped) {
		t.Fatal(err)
	}
}

func TestStartFailure(t *testing.T) {
	for _, mode := range []string{"early-exit", "incompatible", "error", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			timeout := 10 * time.Second
			if mode == "timeout" {
				timeout = 300 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			s, err := Start(ctx, helperCommand(t, mode))
			if err == nil {
				_ = s.Close()
				t.Fatal("unexpected success")
			}
			if strings.Contains(err.Error(), "private-token") {
				t.Fatal("unredacted error")
			}
			if !errors.Is(err, ErrInitializationStopped) || errors.Is(err, ErrTerminationUnconfirmed) || errors.Is(err, ErrNotStarted) {
				t.Fatal("missing initialization cleanup confirmation", err)
			}
			if errors.Is(err, context.DeadlineExceeded) != (mode == "timeout") {
				t.Fatal(err)
			}
		})
	}
}

func TestUnexpectedExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s, err := Start(ctx, helperCommand(t, "late-exit"))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	case <-ctx.Done():
		t.Fatal("exit unobserved")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCancelWaitsForDescendant(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	cmd := helperCommand(t, "child-tree")
	cmd.Env = append(cmd.Env, "BATONIC_TEST_ADDRESS="+listener.Addr().String())
	s, err := Start(ctx, cmd)
	if err != nil {
		t.Fatal(err)
	}
	c, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	cancel()
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("tree cleanup did not finish")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("descendant still holds connection")
	}
}

func TestRecordedTreeLiveness(t *testing.T) {
	cmd := helperCommand(t, "noisy")
	var key string
	cmd.RecordTree = func(k string) error { key = k; return nil }
	s, err := Start(t.Context(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if key == "" || TreeEmpty(key) || TreeEmpty("") || TreeEmpty("foreign:1") {
		t.Fatal("invalid tree proof")
	}
	if err = s.Close(); err != nil || !TreeEmpty(key) {
		t.Fatal("missing exit proof", err)
	}
}

// Simulate loss of the ACP leader without running Server.supervise. The
// descendant holds a loopback connection until this test releases it.
func TestOrphanedTree(t *testing.T) {
	if os.Getenv("BATONIC_TEST_LEADER") == "1" {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestACPHelper$", "--", "child")
		child.Env = []string{"BATONIC_TEST_SERVER=1", "BATONIC_TEST_ADDRESS=" + os.Getenv("BATONIC_TEST_ADDRESS")}
		if err := child.Run(); err != nil {
			t.Fatal(err)
		}
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOrphanedTree$")
	cmd.Dir = helperCommand(t, "child").Dir
	cmd.Env = []string{"BATONIC_TEST_LEADER=1", "BATONIC_TEST_ADDRESS=" + listener.Addr().String()}
	tree, key, err := startOwnedTree(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.release()
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("leader was not killed")
	}
	if TreeEmpty(key) {
		t.Fatal("surviving descendant ignored")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if !tree.waitEmpty() || !TreeEmpty(key) {
		t.Fatal("group still populated")
	}
}
