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
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func reply(id int, result string) {
	fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":%s}`+"\n", id, result)
}

func rpcError(id, code int) {
	fmt.Printf(`{"jsonrpc":"2.0","id":%d,"error":{"code":%d,"message":"private-token"}}`+"\n", id, code)
}

func serveSessions(ctx context.Context, scanner *bufio.Scanner, mode string, id int) {
	// Establish the trace before replying to initialize. The cancellation
	// peer must be able to receive both kinds of cancellation without opening
	// or closing a file during the supervisor's bounded grace period.
	var trace io.WriteCloser
	var err error
	if addr := os.Getenv("BATONIC_TEST_TRACE"); addr != "" {
		dialer := net.Dialer{Timeout: time.Second}
		trace, err = dialer.DialContext(ctx, "tcp", addr)
	} else {
		trace, err = os.OpenFile("trace", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	}
	if err != nil {
		os.Exit(1)
	}
	defer func() { _ = trace.Close() }()
	capabilities := `{"loadSession":true,"sessionCapabilities":{"resume":{}}}`
	switch mode {
	case "session-load":
		capabilities = `{"loadSession":true}`
	case "session-none":
		capabilities = `{}`
	}
	reply(id, `{"protocolVersion":1,"agentCapabilities":`+capabilities+`}`)
	for scanner.Scan() {
		var msg rpcMessage
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			os.Exit(1)
		}
		var params struct {
			SessionID string
			Cwd       string
		}
		if json.Unmarshal(msg.Params, &params) != nil {
			os.Exit(1)
		}
		if _, err := fmt.Fprintln(trace, msg.Method, params.SessionID); err != nil {
			os.Exit(1)
		}
		switch msg.Method {
		case "session/prompt":
			servePrompt(scanner, mode, msg.ID, params.SessionID)
			continue
		case "session/set_config_option":
			if mode == "session-unconfirmed" {
				reply(msg.ID, optionResult("read"))
			} else {
				reply(msg.ID, optionResult("edit"))
			}
			continue
		case "session/cancel":
			return
		case "$/cancel_request":
			continue
		}
		if params.Cwd != os.Getenv("EXPECTED_DIR") {
			os.Exit(1)
		}
		if mode == "session-codex" && (msg.Method == "session/new" || msg.Method == "session/resume") {
			value := os.Getenv("TEST_ACP_MODE")
			reply(msg.ID, fmt.Sprintf(`{"sessionId":"A","configOptions":[{"id":"mode","name":"Mode","type":"select","currentValue":%q,"options":[{"name":"Codex","value":%q}]}]}`, value, value))
			continue
		}
		switch msg.Method {
		case "session/new":
			if mode == "session-auth" {
				rpcError(msg.ID, -32000)
				continue
			}
			sid := os.Getenv("NEW_ID")
			if err := os.WriteFile("saved-"+sid, nil, 0600); err != nil {
				os.Exit(1)
			}
			if mode == "session-options" || mode == "session-unconfirmed" {
				reply(msg.ID, optionResult("read"))
			} else {
				reply(msg.ID, fmt.Sprintf(`{"sessionId":%q}`, sid))
			}
		case "session/resume", "session/load":
			if msg.Method == "session/resume" && mode == "session-fallback" {
				rpcError(msg.ID, -32601)
				continue
			}
			if _, err := os.Stat("saved-" + params.SessionID); err != nil {
				rpcError(msg.ID, -32002)
				continue
			}
			if msg.Method == "session/load" || mode == "session-wrong-replay" {
				sid := params.SessionID
				if mode == "session-wrong-replay" {
					sid = "wrong"
				}
				fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"old"}}}}`+"\n", sid)
			}
			switch mode {
			case "session-wrong-id":
				reply(msg.ID, `{"sessionId":"wrong"}`)
			case "session-conflict":
				reply(msg.ID, optionResult("edit"))
			case "session-options":
				reply(msg.ID, optionResult("read"))
			case "session-ambiguous":
				reply(msg.ID, `null`)
			default:
				reply(msg.ID, `{}`)
			}
		default:
			rpcError(msg.ID, -32601)
		}
	}
}

func startSessionServer(t *testing.T, dir, mode, newID string, role Role, configure ...func(*Command)) *Server {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := helperCommand(t, "session-"+mode)
	cmd.Dir = dir
	cmd.Role = role
	cmd.Agent = "test-agent"
	cmd.Env = append(cmd.Env, "EXPECTED_DIR="+dir, "NEW_ID="+newID)
	for _, f := range configure {
		f(&cmd)
	}
	s, err := Start(ctx, cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func newConversation(t *testing.T, dir, id string, role Role) Reference {
	t.Helper()
	s := startSessionServer(t, dir, "resume", id, role)
	var saved Reference
	ref, err := s.Open(t.Context(), nil, func(_ context.Context, r Reference) error { saved = r; return nil })
	if err != nil || !reflect.DeepEqual(saved, ref) || saved.ID != id {
		t.Fatalf("new session %v, %v", ref, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return saved
}

func TestRestoreExactSession(t *testing.T) {
	for _, tc := range []struct {
		mode, trace string
		replay      int
	}{
		{"resume", "session/resume A", 0},
		{"load", "session/load A", 1},
		{"fallback", "session/resume A\nsession/load A", 1},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dir := helperCommand(t, "").Dir
			a := newConversation(t, dir, "A", Coder)
			newConversation(t, dir, "B", Coder)
			s := startSessionServer(t, dir, tc.mode, "", Coder)
			ref, err := s.Open(t.Context(), &a, nil)
			if err != nil || !reflect.DeepEqual(ref, a) {
				t.Fatalf("restore %v %v", ref, err)
			}
			s.session.mu.Lock()
			replay := s.session.updates
			s.session.mu.Unlock()
			if turn, err := s.Prompt(t.Context(), "continue"); err != nil || turn.Updates != 1 {
				t.Fatalf("continuation %v %v", turn, err)
			}
			if replay != tc.replay {
				t.Errorf("consumed %d replay updates", replay)
			}
			data, err := os.ReadFile(filepath.Join(dir, "trace"))
			if err != nil || strings.TrimSpace(string(data)) != "session/new \nsession/new \n"+tc.trace+"\nsession/prompt A" {
				t.Fatalf("trace %q %v", data, err)
			}
		})
	}
}

func TestRefuseUnsafeRestoration(t *testing.T) {
	dir := helperCommand(t, "").Dir
	a := newConversation(t, dir, "A", Coder)
	for _, mode := range []string{"missing", "none", "wrong-id", "wrong-replay", "ambiguous", "empty", "other-agent", "other-role", "other-dir"} {
		t.Run(mode, func(t *testing.T) {
			ref := a
			switch mode {
			case "empty":
				ref.ID = ""
			case "missing":
				ref.ID = "missing"
			case "other-agent":
				ref.Agent = "different"
			case "other-role":
				ref.Role = Reviewer
			case "other-dir":
				ref.Workspace = t.TempDir()
			}
			s := startSessionServer(t, dir, mode, "", Coder)
			if _, err := s.Open(t.Context(), &ref, nil); err == nil || strings.Contains(err.Error(), "private-token") {
				t.Fatalf("unsafe result: %v", err)
			}
		})
	}
	data, err := os.ReadFile(filepath.Join(dir, "trace"))
	if err != nil || strings.Contains(string(data), "session/load") || strings.Count(string(data), "session/new") != 1 {
		t.Fatalf("unexpected fallback %q %v", data, err)
	}
}

func TestIndependentReviews(t *testing.T) {
	dir := helperCommand(t, "").Dir
	c := newConversation(t, dir, "coder", Coder)
	r := newConversation(t, dir, "first", Reviewer)
	s := startSessionServer(t, dir, "resume", "", Reviewer)
	if _, err := s.Open(t.Context(), &c, nil); err == nil {
		t.Fatal("accepted coder session")
	}
	if ref, err := s.Open(t.Context(), &r, nil); err != nil || !reflect.DeepEqual(ref, r) {
		t.Fatal("review did not resume")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	fresh := newConversation(t, dir, "second", Reviewer)
	if fresh.ID == r.ID {
		t.Fatal("review did not start fresh")
	}
}

func TestRecordingFailurePreventsReplacement(t *testing.T) {
	dir := helperCommand(t, "").Dir
	s := startSessionServer(t, dir, "resume", "A", Coder)
	save := func(context.Context, Reference) error { return errors.New("private-token") }
	if _, err := s.Open(t.Context(), nil, save); err == nil || strings.Contains(err.Error(), "private-token") {
		t.Fatal("failed to handle recording error")
	}
	if _, err := s.Open(t.Context(), nil, func(context.Context, Reference) error { return nil }); err == nil {
		t.Fatal("accepted replacement")
	}
}

func TestAuthenticationRequired(t *testing.T) {
	s := startSessionServer(t, helperCommand(t, "").Dir, "auth", "", Coder)
	if _, err := s.Open(t.Context(), nil, record); !errors.Is(err, ErrAuthentication) || strings.Contains(err.Error(), "private-token") {
		t.Fatalf("unexpected authentication error %v", err)
	}
	if _, err := s.Prompt(t.Context(), "blocked"); err == nil {
		t.Fatal("prompt accepted without authentication")
	}
}
