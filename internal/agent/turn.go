package agent

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

var (
	// ErrPermission requires human intervention. Continuation is forbidden.
	ErrPermission = errors.New("ACP server requested additional permission or human input")
	// ErrTurnLimit means the run consumed its full prompt budget.
	ErrTurnLimit = errors.New("ACP turn limit reached")
)

// Turn reports protocol activity. Only a local Reviewer can supply bounded
// message text. The dispatcher validates its binding separately.
type Turn struct {
	Message    string
	StopReason acp.StopReason
	Updates    int
}

// Prompt sends one turn in the recorded session. Callers decide whether to
// continue using external evidence. Cancellation shuts down the writer.
func (s *Server) Prompt(ctx context.Context, text string) (Turn, error) {
	if err := ctx.Err(); err != nil {
		return Turn{}, err
	}
	state := &s.session
	state.mu.Lock()
	switch {
	case state.blocked != nil:
		err := state.blocked
		state.mu.Unlock()
		return Turn{}, err
	case !state.ready || state.busy:
		state.mu.Unlock()
		return Turn{}, errors.New("ACP session is not ready for a prompt")
	case state.turns >= s.maxTurns:
		state.mu.Unlock()
		return Turn{}, ErrTurnLimit
	}
	state.turns++
	state.busy = true
	state.message = ""
	id := acp.SessionId(state.id)
	before := state.updates
	state.mu.Unlock()

	// A blocked pipe write also has to be interrupted on cancellation.
	stop := context.AfterFunc(ctx, s.stop)
	response, err := acp.SendRequest[acp.PromptResponse](s.conn, ctx, acp.AgentMethodSessionPrompt, acp.PromptRequest{
		SessionId: id, Prompt: []acp.ContentBlock{acp.TextBlock(text)},
	})
	stop()
	if ctx.Err() != nil {
		// A permission request can race cancellation. Wait for shutdown
		// before reading the final block so the caller cannot resume past it.
		closeErr := s.Close()
		state.mu.Lock()
		blocked := state.blocked
		state.mu.Unlock()
		return Turn{}, errors.Join(ctx.Err(), blocked, closeErr)
	}
	state.mu.Lock()
	state.busy = false
	message := state.message
	state.message = ""
	if state.blocked == nil && (err != nil || response.StopReason == "") {
		state.blocked = errors.New("ACP turn failed or was interrupted")
	}
	blocked := state.blocked
	updates := state.updates - before
	state.mu.Unlock()
	if blocked != nil {
		return Turn{}, errors.Join(blocked, s.Close())
	}
	return Turn{Message: message, StopReason: response.StopReason, Updates: updates}, nil
}

// Give a live server time to handle session/cancel and permission replies.
// A wedged peer cannot prevent the supervisor from killing the process tree.
func (s *Server) interrupt(ctx context.Context) {
	state := &s.session
	state.mu.Lock()
	id, busy := state.id, state.busy
	state.mu.Unlock()
	if !busy {
		return
	}
	grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), 300*time.Millisecond)
	defer cancel()
	go func() {
		_ = s.conn.SendNotification(grace, acp.AgentMethodSessionCancel, acp.CancelNotification{SessionId: acp.SessionId(id)})
	}()
	select {
	case <-s.conn.Done():
	case <-grace.Done():
	}
}

func (s *Server) handle(_ context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
	state := &s.session
	state.mu.Lock()
	defer state.mu.Unlock()
	switch method {
	case acp.ClientMethodSessionRequestPermission:
		state.blocked = ErrPermission
		s.stop()
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	case acp.ClientMethodElicitationCreate:
		state.blocked = ErrPermission
		s.stop()
		return acp.CreateElicitationCancel{Action: "cancel"}, nil
	case acp.ClientMethodSessionUpdate:
		if err := state.update(params); err != nil {
			state.blocked = err
			s.stop()
			return nil, acp.NewInvalidParams(nil)
		}
		return nil, nil
	default:
		return nil, acp.NewMethodNotFound(method)
	}
}

// The SDK waits for preceding notifications before returning a response.
// Replay is counted separately from turns. Ignore historical option changes.
func (state *sessionState) update(params json.RawMessage) error {
	var n struct {
		ID     string `json:"sessionId"`
		Update struct {
			Kind    string          `json:"sessionUpdate"`
			Content json.RawMessage `json:"content"`
			Mode    string          `json:"currentModeId"`
			settings
		} `json:"update"`
	}
	if json.Unmarshal(params, &n) != nil || !state.claimed || n.ID == "" || state.id != "" && n.ID != state.id {
		return errSession
	}
	state.id = n.ID
	state.updates++
	if state.capture && state.busy && n.Update.Kind == "agent_message_chunk" && len(state.message) <= 1024 {
		var c struct{ Type, Text string }
		if json.Unmarshal(n.Update.Content, &c) != nil || c.Type != "text" || len(state.message)+len(c.Text) > 1024 {
			state.message = "\x00"
		} else {
			state.message += c.Text
		}
	}
	if state.effective == nil {
		return nil
	}
	switch n.Update.Kind {
	case "current_mode_update":
		if n.Update.Mode == "" || state.effective["mode"] != n.Update.Mode {
			return ErrOptions
		}
	case "config_option_update":
		current, err := n.Update.current()
		if err != nil || !maps.Equal(current, state.effective) {
			return ErrOptions
		}
	}
	return nil
}
