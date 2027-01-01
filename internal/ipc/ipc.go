// Package ipc implements one bounded request per authenticated local connection.
package ipc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/xiefenga/batonic/internal/store"
)

const (
	timeout     = 3 * time.Second
	maxClients  = 8
	maxRows     = 256
	maxResponse = 64 << 10
)

// Endpoint selects the current OS account. Its zero value is the daemon endpoint.
type Endpoint struct{ suffix string }

// Isolated returns a separate namespace for offline tests.
func Isolated(id uint64) Endpoint { return Endpoint{suffix: fmt.Sprintf("-test-%x", id)} }

// Response is the complete allowlist of live daemon metadata.
type Response struct {
	Retry    *RetryResult `json:",omitempty"`
	Command  string
	Refused  bool `json:",omitempty"`
	Reloaded bool `json:",omitempty"`
	Enabled  int
	Projects []store.ProjectSummary
	Tasks    []store.TaskSummary
	More     bool
	Activity
}

// Activity contains mutually exclusive opaque run IDs for a single status sample.
type Activity struct {
	Recovering []string `json:",omitempty"`
	Active     []string `json:",omitempty"`
	Verifying  []string `json:",omitempty"`
	Waiting    []string `json:",omitempty"`
}

func validCommand(cmd string) bool {
	switch cmd {
	case "status", "projects", "tasks", "stop":
		return true
	}
	_, ok := parseCommand(cmd)
	_, probe := retryProbe(cmd)
	return ok || probe || isReload(cmd) || hasDigest(cmd, "controls ") || hasDigest(cmd, "messages ")
}

func (r Response) valid(cmd string) bool {
	c, ok := parseCommand(cmd)
	if (c.Action == "retry" && !r.Refused) != (r.Retry != nil) || r.Retry != nil && !r.Retry.valid() {
		return false
	}
	if r.Refused && !ok {
		return false
	}
	if r.Reloaded && !isReload(cmd) || !validCommand(cmd) || r.Command != cmd || r.Enabled < 0 || cmd != "status" && r.Enabled != 0 ||
		cmd != "projects" && r.Projects != nil || cmd != "tasks" && r.Tasks != nil ||
		len(r.Projects)+len(r.Tasks) > maxRows || r.More && len(r.Projects)+len(r.Tasks) != maxRows {
		return false
	}
	seen := make(map[string]bool)
	for _, ids := range [][]string{r.Active, r.Verifying, r.Waiting, r.Recovering} {
		if len(ids)+len(seen) > maxRows || cmd != "status" && ids != nil {
			return false
		}
		for _, id := range ids {
			if len(id) != 32 || seen[id] {
				return false
			}
			if _, err := hex.DecodeString(id); err != nil {
				return false
			}
			seen[id] = true
		}
	}
	for _, p := range r.Projects {
		if p.ID <= 0 {
			return false
		}
	}
	for _, t := range r.Tasks {
		if t.ID <= 0 || t.ProjectID <= 0 || t.Issue <= 0 || t.Version <= 0 {
			return false
		}
		switch t.Phase {
		case "Pending", "Waiting", "Coding", "Reviewing", "Blocked", "RunningReview", "Repairing", "AwaitingMerge", "Done":
		default:
			return false
		}
	}
	return true
}

var errProtocol = errors.New("invalid local control message")

func readLine(c io.Reader, n int) ([]byte, error) {
	line, err := bufio.NewReaderSize(c, n).ReadSlice('\n')
	if err != nil {
		return nil, err
	}
	return line[:len(line)-1], nil
}

// Call contacts only the live daemon. A failed stop is never retried.
func (e Endpoint) Call(ctx context.Context, cmd string) (Response, error) {
	if !validCommand(cmd) {
		return Response{}, errProtocol
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c, err := e.dial(ctx)
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = c.Close() }()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if _, err := io.WriteString(c, "v1 "+cmd+"\n"); err != nil {
		return Response{}, err
	}
	line, err := readLine(c, maxResponse)
	if err != nil {
		return Response{}, err
	}
	var r Response
	if json.Unmarshal(line, &r) != nil || !r.valid(cmd) {
		return Response{}, errProtocol
	}
	// Require canonical encoding to reject extra, duplicate and case-folded keys.
	expected, err := json.Marshal(r)
	if err != nil || !bytes.Equal(expected, line) {
		return Response{}, errProtocol
	}
	return r, nil
}

// Server owns the listener and all accepted connections.
type Server struct {
	autoMerge       func(context.Context, MergeTarget) (MergeResult, MergeSubmit)
	merge           func(context.Context, []byte) MergeResult
	messagesCommand string
	message         func(context.Context, []byte) string
	canRetry        func(context.Context, string) bool
	retry           func(context.Context, string) (*RetryResult, error)
	controlsCommand string
	reloadCommand   string
	reload          func(context.Context) bool
	listener        *listener
	control         func(context.Context, string) error
	// Activity samples up to the requested number of live runs. Set before Serve.
	Activity func(limit int) Activity
}

// Listen reserves the endpoint while the caller holds the polling lock.
func (e Endpoint) Listen(ctx context.Context) (*Server, error) {
	l, err := e.listen(ctx)
	if err != nil {
		return nil, err
	}
	return &Server{listener: l}, nil
}

// Serve stops polling on listener failure or an authenticated stop request.
// It closes the listener and joins all handlers before returning.
func (s *Server) Serve(ctx context.Context, stop context.CancelFunc, db *store.Store, enabled int) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	defer s.listener.close()
	defer stop()
	slots := make(chan struct{}, maxClients)
	for {
		select {
		case <-ctx.Done():
			return nil
		case slots <- struct{}{}:
		}
		c, err := s.listener.accept(ctx)
		if err != nil {
			<-slots
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		wg.Go(func() {
			defer func() { <-slots }()
			defer func() { _ = c.Close() }()
			request, cancel := context.WithTimeout(ctx, mergeTimeout)
			initial := time.AfterFunc(timeout, cancel)
			defer initial.Stop()
			defer cancel()
			if !c.authenticate(request) {
				return
			}
			line, err := readLine(c, 6*store.MessageLimit+1024)
			if err != nil || request.Err() != nil {
				return
			}
			if s.merge != nil && bytes.HasPrefix(line, []byte("merge ")) {
				if !initial.Stop() {
					return
				}
				result := s.merge(request, line)
				if data, err := json.Marshal(result); err == nil {
					_, _ = c.Write(append(data, '\n'))
				}
				return
			}
			s.handle(request, c, stop, db, enabled, line)
		})
	}
}

func (s *Server) handle(ctx context.Context, c io.ReadWriter, stop context.CancelFunc, db *store.Store, enabled int, line []byte) {
	var err error
	if ctx.Err() == nil && s.message != nil && bytes.HasPrefix(line, []byte("message ")) {
		_, _ = io.WriteString(c, s.message(ctx, line)+"\n")
		return
	}
	if len(line) >= 160 || !bytes.HasPrefix(line, []byte("v1 ")) || ctx.Err() != nil {
		return
	}
	cmd := string(line[3:])
	r := Response{Command: cmd}
	switch cmd {
	case "status":
		r.Enabled = enabled
		if s.Activity != nil {
			r.Activity = s.Activity(maxRows)
		}
	case "projects":
		r.Projects, err = db.Projects(ctx, maxRows+1)
		if len(r.Projects) > maxRows {
			r.More = true
			r.Projects = r.Projects[:maxRows]
		}
	case "tasks":
		r.Tasks, err = db.Tasks(ctx, maxRows+1)
		if len(r.Tasks) > maxRows {
			r.More = true
			r.Tasks = r.Tasks[:maxRows]
		}
	case "stop":
		defer stop()
	case s.messagesCommand:
		if s.message == nil {
			return
		}
	case s.controlsCommand:
		if s.control == nil {
			return
		}
	case s.reloadCommand:
		if s.reload == nil {
			return
		}
		r.Reloaded = s.reload(ctx)
	default:
		if _, probe := retryProbe(cmd); probe {
			if s.retry == nil || s.canRetry == nil || !s.canRetry(ctx, cmd) {
				return
			}
		} else if ctrl, ok := parseCommand(cmd); ok && ctrl.Action == "retry" && s.retry != nil {
			r.Retry, err = s.retry(ctx, cmd)
		} else if !ok || ctrl.Action == "retry" || s.control == nil {
			return
		} else {
			err = s.control(ctx, cmd)
		}
		if errors.Is(err, ErrRefused) {
			r.Refused = true
			err = nil
		}
	}
	if err != nil || !r.valid(cmd) {
		return
	}
	data, err := json.Marshal(r)
	if err == nil && len(data) < maxResponse {
		_, _ = c.Write(append(data, '\n'))
	}
}
