package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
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
		{"approval", ErrPermission}, {"input", ErrPermission}, {"change", ErrOptions}, {"error", nil}, {"crash", nil}, {"hang", context.DeadlineExceeded},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dir := helperCommand(t, "").Dir
			s := startSessionServer(t, dir, tc.mode, "A", Coder)
			if _, err := s.Open(t.Context(), nil, record); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err := s.Prompt(ctx, "private-token")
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
			if tc.mode == "hang" {
				data, err := os.ReadFile(filepath.Join(dir, "trace"))
				if err != nil || !strings.Contains(string(data), "session/cancel A") {
					t.Fatalf("missing cancellation: %s", data)
				}
			}
		})
	}
}
