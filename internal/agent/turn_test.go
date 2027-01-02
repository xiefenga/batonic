package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func optionResult(value string) string {
	return fmt.Sprintf(`{"sessionId":"A","configOptions":[{"id":"mode","name":"Mode","type":"select","currentValue":%q,"options":[{"name":"Read","value":"read"},{"name":"Edit","value":"edit"}]}]}`, value)
}

func servePrompt(scanner *bufio.Scanner, mode string, id int, sid string) {
	switch mode {
	case "session-approval", "session-input":
		request, want := "session/request_permission", `"outcome":"cancelled"`
		if mode == "session-input" {
			request, want = "elicitation/create", `"action":"cancel"`
		}
		fmt.Printf(`{"jsonrpc":"2.0","method":%q,"id":123,"params":{"sessionId":%q}}`+"\n", request, sid)
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), want) {
				if err := os.WriteFile("cancelled", nil, 0600); err != nil {
					os.Exit(1)
				}
				break
			}
		}
	case "session-error":
		rpcError(id, -32603)
		return
	case "session-hang":
		return
	case "session-crash":
		os.Exit(1)
	case "session-change":
		fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"current_mode_update","currentModeId":"changed"}}}`+"\n", sid)
	default:
		fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"private-token"}}}}`+"\n", sid)
	}
	reply(id, `{"stopReason":"end_turn"}`)
}

func record(context.Context, Reference) error { return nil }

func TestEffectiveOptions(t *testing.T) {
	dir := helperCommand(t, "").Dir
	withMode := func(value string) func(*Command) {
		return func(c *Command) { c.Options = map[string]string{"mode": value} }
	}
	s := startSessionServer(t, dir, "options", "A", Coder)
	ref, err := s.Open(t.Context(), nil, record)
	if err != nil || ref.Options["mode"] != "read" {
		t.Fatalf("inherit: %v %v", ref, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	explicit := startSessionServer(t, dir, "options", "A", Coder, withMode("edit"))
	actual, err := explicit.Open(t.Context(), nil, record)
	if err != nil || actual.Options["mode"] != "edit" {
		t.Fatalf("override: %v %v", actual, err)
	}
	if err := explicit.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode, value string
		saved       *Reference
	}{
		{"options", "unsupported", nil},
		{"unconfirmed", "edit", nil},
		{"conflict", "read", &ref},
		{"options", "edit", &ref},
		{"resume", "read", &ref},
	} {
		t.Run(tc.mode+"-"+tc.value, func(t *testing.T) {
			s := startSessionServer(t, dir, tc.mode, "A", Coder, withMode(tc.value))
			if _, err := s.Open(t.Context(), tc.saved, record); !errors.Is(err, ErrOptions) {
				t.Fatal(err)
			}
			if _, err := s.Prompt(t.Context(), "blocked"); err == nil {
				t.Fatal("continued after conflict")
			}
		})
	}
}

func TestTurnBudget(t *testing.T) {
	dir := helperCommand(t, "").Dir
	s := startSessionServer(t, dir, "resume", "A", Coder, func(c *Command) { c.MaxTurns = 2 })
	if _, err := s.Open(t.Context(), nil, func(ctx context.Context, _ Reference) error {
		if _, err := s.Prompt(ctx, "too early"); err == nil {
			t.Fatal("prompt before durable recording")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		turn, err := s.Prompt(t.Context(), "continue")
		if err != nil || turn.StopReason != "end_turn" || turn.Updates != 1 {
			t.Fatalf("turn %v %v", turn, err)
		}
	}
	if _, err := s.Prompt(t.Context(), "extra"); !errors.Is(err, ErrTurnLimit) {
		t.Fatal(err)
	}
}

func TestTurnBlocks(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want error
	}{
		{"approval", ErrPermission}, {"input", ErrPermission}, {"change", ErrOptions}, {"error", nil}, {"crash", nil}, {"hang", context.DeadlineExceeded}, {"cancel", context.Canceled},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dir := helperCommand(t, "").Dir
			var listener *net.TCPListener
			mode := tc.mode
			if mode == "hang" || mode == "cancel" {
				mode = "hang"
				var err error
				listener, err = net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = listener.Close() }()
			}
			s := startSessionServer(t, dir, mode, "A", Coder, func(c *Command) {
				if listener != nil {
					c.Env = append(c.Env, "BATONIC_TEST_TRACE="+listener.Addr().String())
				}
			})
			if _, err := s.Open(t.Context(), nil, record); err != nil {
				t.Fatal(err)
			}
			var err error
			if listener != nil {
				err = cancelHangingPrompt(t, s, listener, tc.mode == "cancel")
			} else {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				_, err = s.Prompt(ctx, "private-token")
			}
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) || strings.Contains(err.Error(), "private-token") {
				t.Fatalf("unsafe error %v", err)
			}
			select {
			case <-s.Done():
			default:
				t.Fatal("writer not stopped")
			}
			if _, err := s.Prompt(t.Context(), "blocked"); err == nil {
				t.Fatal("continued blocked run")
			}
			if errors.Is(tc.want, ErrPermission) {
				if _, err := os.Stat(filepath.Join(dir, "cancelled")); err != nil {
					t.Fatal("request not cancelled")
				}
			}
		})
	}
}

// The helper connects before initialization and acknowledges the exact session
// on receipt of the prompt. Exercise both a real deadline and explicit cancel.
func cancelHangingPrompt(t *testing.T, s *Server, l *net.TCPListener, explicit bool) error {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	if err := l.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	trace := bufio.NewScanner(conn)
	if !trace.Scan() || trace.Text() != "session/new " {
		t.Fatalf("missing session: %q %v", trace.Text(), trace.Err())
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.Prompt(ctx, "private-token"); done <- err }()
	if !trace.Scan() || trace.Text() != "session/prompt A" {
		t.Fatalf("missing prompt: %q %v", trace.Text(), trace.Err())
	}
	if explicit {
		cancel()
	}
	// The SDK can also send a request cancellation. It cannot substitute for
	// the ACP session cancellation, and the two can arrive in either order.
	for trace.Scan() {
		if trace.Text() == "session/cancel A" {
			select {
			case err := <-done:
				return err
			case <-time.After(time.Until(deadline)):
				t.Fatal("prompt did not stop after cancellation")
			}
		}
	}
	t.Fatalf("missing cancellation: %v", trace.Err())
	return nil
}

func TestLocalReviewChunks(t *testing.T) {
	state := sessionState{id: "A", claimed: true, capture: true}
	send := func(kind, text string) {
		t.Helper()
		if err := state.update([]byte(fmt.Sprintf(`{"sessionId":"A","update":{"sessionUpdate":%q,"content":{"type":"text","text":%q}}}`, kind, text))); err != nil {
			t.Fatal(err)
		}
	}
	send("agent_message_chunk", "replayed")
	state.busy = true
	send("agent_thought_chunk", "private")
	send("agent_message_chunk", "PASS ")
	send("agent_message_chunk", "123")
	if state.message != "PASS 123" {
		t.Fatal("captured replay or missed chunks")
	}
	send("agent_message_chunk", strings.Repeat("X", 1025))
	if state.message != "\x00" {
		t.Fatal("accepted oversized review")
	}
}
