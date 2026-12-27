package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	acp "github.com/coder/acp-go-sdk"
)

// Role identifies the independent conversation to which a session belongs.
type Role string

const (
	// Coder owns implementation and repair sessions.
	Coder Role = "coder"
	// Reviewer owns independent review sessions.
	Reviewer Role = "reviewer"
)

// Reference is the durable binding required to restore a conversation.
// ID is an opaque server value. Never select sessions by recency.
type Reference struct {
	Agent     string
	Role      Role
	Workspace string
	ID        string
}

type sessionState struct {
	mu      sync.Mutex
	claimed bool
	id      string
	updates int
	blocked error
}

var errSession = errors.New("cannot verify the ACP session identity")

// Open creates a session when saved is nil, or restores exactly the supplied
// reference. A fresh review uses a new server with no saved reference. The
// caller must durably record a new reference in save before Open succeeds.
// Each server permits a single attempt, including on ambiguous errors.
func (s *Server) Open(ctx context.Context, saved *Reference, save func(context.Context, Reference) error) (Reference, error) {
	ref := s.binding
	if ref.Agent == "" || (ref.Role != Coder && ref.Role != Reviewer) {
		return Reference{}, errSession
	}
	if saved != nil {
		ref.ID = saved.ID
		if ref != *saved || strings.TrimSpace(ref.ID) == "" {
			return Reference{}, errSession
		}
	} else if save == nil {
		return Reference{}, errors.New("missing ACP session recorder")
	}
	if err := ctx.Err(); err != nil {
		return Reference{}, err
	}
	state := &s.session
	state.mu.Lock()
	if state.claimed {
		state.mu.Unlock()
		return Reference{}, errors.New("ACP server already used for a session")
	}
	state.claimed = true
	state.id = ref.ID
	state.mu.Unlock()

	if saved == nil {
		response, err := acp.SendRequest[acp.NewSessionResponse](s.conn, ctx, acp.AgentMethodSessionNew, acp.NewSessionRequest{Cwd: ref.Workspace})
		if err != nil {
			return Reference{}, sessionError(ctx)
		}
		ref.ID = string(response.SessionId)
	} else if err := s.restore(ctx, ref); err != nil {
		return Reference{}, err
	}

	if err := state.confirm(ref.ID); err != nil {
		return Reference{}, err
	}
	if saved == nil {
		if err := save(ctx, ref); err != nil {
			return Reference{}, errors.New("cannot record ACP session")
		}
	}
	return ref, nil
}

func (state *sessionState) confirm(id string) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.blocked != nil {
		return state.blocked
	}
	if strings.TrimSpace(id) == "" || state.id != "" && state.id != id {
		return errSession
	}
	state.id = id
	return nil
}

// ACP normally returns the ID only on creation. If a peer also returns
// one on resume or load, it must agree with the requested ID.
type restoredSession struct {
	ID *string `json:"sessionId"`
}

func (s *Server) restore(ctx context.Context, ref Reference) error {
	id := acp.SessionId(ref.ID)
	if s.caps.SessionCapabilities.Resume != nil {
		result, err := acp.SendRequest[*restoredSession](s.conn, ctx, acp.AgentMethodSessionResume, acp.ResumeSessionRequest{SessionId: id, Cwd: ref.Workspace})
		if err == nil {
			return result.check(ref.ID)
		}
		var rpc *acp.RequestError
		// Only JSON-RPC method-not-found is unambiguous. Never retry a
		// missing session, transport failure or permission failure as load.
		if !errors.As(err, &rpc) || rpc.Code != -32601 {
			return sessionError(ctx)
		}
	}
	if !s.caps.LoadSession {
		return errors.New("server cannot restore this ACP session")
	}
	result, err := acp.SendRequest[*restoredSession](s.conn, ctx, acp.AgentMethodSessionLoad, acp.LoadSessionRequest{SessionId: id, Cwd: ref.Workspace})
	if err != nil {
		return sessionError(ctx)
	}
	return result.check(ref.ID)
}

func (result *restoredSession) check(id string) error {
	if result == nil || result.ID != nil && *result.ID != id {
		return errSession
	}
	return nil
}

func sessionError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New("ACP session request failed; verify the saved session and agent access")
}

// SendRequest waits for notifications preceding the response. Consume replay
// here without forwarding historical content or treating it as current work.
func (s *Server) handle(_ context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
	if method != acp.ClientMethodSessionUpdate {
		return nil, acp.NewMethodNotFound(method)
	}
	var n struct {
		ID string `json:"sessionId"`
	}
	state := &s.session
	state.mu.Lock()
	defer state.mu.Unlock()
	if json.Unmarshal(params, &n) != nil || !state.claimed || n.ID == "" || state.id != "" && n.ID != state.id {
		state.blocked = errSession
		return nil, acp.NewInvalidParams(nil)
	}
	state.id = n.ID
	state.updates++
	return nil, nil
}
