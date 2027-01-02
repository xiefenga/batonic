package agent

import (
	"context"
	"errors"
	"maps"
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
	Options   map[string]string
}

type sessionState struct {
	capture   bool
	message   string
	mu        sync.Mutex
	claimed   bool
	id        string
	updates   int
	blocked   error
	ready     bool
	busy      bool
	turns     int
	effective map[string]string
}

// ErrAuthentication signals that the local agent needs the user to sign in.
var ErrAuthentication = errors.New("ACP agent requires authentication")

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
		if ref.Workspace != saved.Workspace || ref.Role != saved.Role || ref.Agent != saved.Agent || strings.TrimSpace(ref.ID) == "" {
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

	stop := context.AfterFunc(ctx, s.stop)
	defer stop()
	var result *sessionResponse
	var err error
	if saved == nil {
		result, err = acp.SendRequest[*sessionResponse](s.conn, ctx, acp.AgentMethodSessionNew, acp.NewSessionRequest{Cwd: ref.Workspace})
		if err != nil {
			return Reference{}, sessionError(ctx, err)
		}
		if result == nil || result.ID == nil {
			return Reference{}, errSession
		}
		ref.ID = *result.ID
	} else {
		result, err = s.restore(ctx, ref)
		if err != nil {
			return Reference{}, err
		}
		if result == nil || result.ID != nil && *result.ID != ref.ID {
			return Reference{}, errSession
		}
	}
	if err := state.confirm(ref.ID); err != nil {
		return Reference{}, err
	}
	ref.Options, err = s.configure(ctx, ref.ID, result.settings, saved)
	if err != nil {
		return Reference{}, err
	}
	state.mu.Lock()
	state.effective = maps.Clone(ref.Options)
	state.mu.Unlock()
	if saved == nil {
		if err := save(ctx, ref); err != nil {
			return Reference{}, errors.New("cannot record ACP session")
		}
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.blocked != nil {
		return Reference{}, state.blocked
	}
	if err := ctx.Err(); err != nil {
		return Reference{}, err
	}
	state.ready = true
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
type sessionResponse struct {
	settings
	ID *string `json:"sessionId"`
}

func (s *Server) restore(ctx context.Context, ref Reference) (*sessionResponse, error) {
	id := acp.SessionId(ref.ID)
	if s.caps.SessionCapabilities.Resume != nil {
		result, err := acp.SendRequest[*sessionResponse](s.conn, ctx, acp.AgentMethodSessionResume, acp.ResumeSessionRequest{SessionId: id, Cwd: ref.Workspace})
		if err == nil {
			return result, nil
		}
		var rpc *acp.RequestError
		// Only JSON-RPC method-not-found is unambiguous. Never retry a
		// missing session, transport failure or permission failure as load.
		if !errors.As(err, &rpc) || rpc.Code != -32601 {
			return nil, sessionError(ctx, err)
		}
	}
	if !s.caps.LoadSession {
		return nil, errors.New("server cannot restore this ACP session")
	}
	result, err := acp.SendRequest[*sessionResponse](s.conn, ctx, acp.AgentMethodSessionLoad, acp.LoadSessionRequest{SessionId: id, Cwd: ref.Workspace})
	if err != nil {
		return nil, sessionError(ctx, err)
	}
	return result, nil
}

func sessionError(ctx context.Context, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var rpc *acp.RequestError
	if errors.As(cause, &rpc) && rpc.Code == -32000 {
		return ErrAuthentication
	}
	return errors.New("ACP session request failed; verify the saved session and agent access")
}
