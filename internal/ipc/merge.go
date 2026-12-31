package ipc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"
	"unicode"
)

const mergeTimeout = time.Minute

// MergeTarget identifies the exact displayed change. Unique requires an
// unambiguous issue match across all projects for the issue-only CLI.
type MergeTarget struct {
	Consent                               string
	Project, Issue, Task, Version, Change int64
	Host, Repository, Head, Target        string
	GitLab, Unique                        bool
}

// MergeResult contains display-safe fields only. A ticket is valid for one
// submit against the original target on the daemon that issued it.
type MergeResult struct {
	Policy, Decision                      string
	State, Reason, Method, Checks, Ticket string
	Queue                                 bool
}

type mergeRequest struct {
	Target MergeTarget
	Ticket string
}

func safeText(s string) bool {
	return s != "" && len(s) <= 1024 && strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

func (r mergeRequest) valid() bool {
	t := r.Target
	if t.Consent != "" && t.Consent != "on" && t.Consent != "off" && t.Consent != "toggle" {
		return false
	}
	_, err := hex.DecodeString(r.Ticket)
	return err == nil && (r.Ticket == "" || len(r.Ticket) == 32) && t.Project > 0 && t.Issue > 0 && t.Task > 0 && t.Version > 0 && t.Change > 0 && safeText(t.Host) && safeText(t.Repository) && safeText(t.Head) && safeText(t.Target)
}

func (r MergeResult) valid(preview bool, consent string) bool {
	if r.State == "ready" && consent != "" {
		if r.Queue || (r.Policy != "manual" && r.Policy != "confirm" && r.Policy != "auto") || (r.Decision != "on" && r.Decision != "off") || (consent != "toggle" && r.Decision != consent) {
			return false
		}
	} else if r.Policy != "" || r.Decision != "" {
		return false
	}
	if r.State == "ready" {
		_, err := hex.DecodeString(r.Ticket)
		return preview && len(r.Ticket) == 32 && err == nil && r.Reason == "" && safeText(r.Checks) && (r.Method == "squash" || r.Method == "merge" || r.Method == "rebase")
	}
	if r.Ticket != "" || r.Checks != "" || r.Method != "" || r.Queue {
		return false
	}
	switch r.State {
	case "refused":
		return safeText(r.Reason)
	case "already-merged", "removed", "removal-unconfirmed":
		return !preview && r.Reason == "" && (consent == "toggle" || consent == "off")
	case "enabled", "disabled":
		return !preview && r.Reason == "" && (consent == "toggle" || consent == "on" && r.State == "enabled" || consent == "off" && r.State == "disabled")
	case "waiting", "pending", "queued", "merged", "uncertain", "rejected":
		return consent == "" && r.Reason == ""
	}
	return false
}

func mergePrefix(home string) string { return "merge " + controlsCommand(home) + " " }

func canonicalMerge(data []byte, dst any) bool {
	if json.Unmarshal(data, dst) != nil {
		return false
	}
	b, err := json.Marshal(dst)
	return err == nil && bytes.Equal(b, data)
}

// Merge previews a change with an empty ticket or submits one previously
// confirmed ticket. A transport failure never triggers a retry.
func (e Endpoint) Merge(ctx context.Context, home string, target MergeTarget, ticket string) (MergeResult, error) {
	req := mergeRequest{target, ticket}
	if !req.valid() {
		return MergeResult{}, errProtocol
	}
	ctx, cancel := context.WithTimeout(ctx, mergeTimeout)
	defer cancel()
	c, err := e.dial(ctx)
	if err != nil {
		return MergeResult{}, err
	}
	defer func() { _ = c.Close() }()
	data, err := json.Marshal(req)
	if err != nil {
		return MergeResult{}, err
	}
	frame := append([]byte(mergePrefix(home)), data...)
	if _, err = c.Write(append(frame, '\n')); err != nil {
		return MergeResult{}, err
	}
	line, err := readLine(c, maxResponse)
	if err != nil {
		return MergeResult{}, err
	}
	var r MergeResult
	if !canonicalMerge(line, &r) || !r.valid(ticket == "", target.Consent) {
		return MergeResult{}, errProtocol
	}
	return r, nil
}

// MergeSubmit executes the exact operation retained by the daemon.
type MergeSubmit func(context.Context) MergeResult

// SetMerge binds a bounded set of single-use previews to this daemon and home.
// Neither credentials nor the daemon's confirmation object cross IPC.
func (s *Server) SetMerge(home string, preview func(context.Context, MergeTarget) (MergeResult, MergeSubmit)) {
	type pending struct {
		target  MergeTarget
		expires time.Time
		submit  MergeSubmit
	}
	var mu sync.Mutex
	tickets := make(map[string]pending)
	stale := MergeResult{State: "refused", Reason: "Confirmation expired or changed. Preview again."}
	s.merge = func(ctx context.Context, line []byte) (result MergeResult) {
		data, ok := bytes.CutPrefix(line, []byte(mergePrefix(home)))
		var req mergeRequest
		if !ok || !canonicalMerge(data, &req) || !req.valid() {
			return stale
		}
		defer func() {
			if !result.valid(req.Ticket == "", req.Target.Consent) {
				result = stale
			}
		}()
		if req.Ticket != "" {
			mu.Lock()
			p, ok := tickets[req.Ticket]
			delete(tickets, req.Ticket)
			mu.Unlock()
			if !ok || p.target != req.Target || !time.Now().Before(p.expires) || ctx.Err() != nil {
				return stale
			}
			return p.submit(ctx)
		}
		handler := preview
		if req.Target.Consent != "" {
			handler = s.autoMerge
		}
		if handler == nil {
			return stale
		}
		r, submit := handler(ctx, req.Target)
		if r.State != "ready" {
			return r
		}
		if submit == nil || ctx.Err() != nil {
			return stale
		}
		var key [16]byte
		rand.Read(key[:])
		r.Ticket = hex.EncodeToString(key[:])
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		for id, p := range tickets {
			if !now.Before(p.expires) || p.target.Task == req.Target.Task {
				delete(tickets, id)
			}
		}
		if len(tickets) >= 64 {
			return MergeResult{State: "refused", Reason: "Too many pending confirmations. Try again later."}
		}
		tickets[r.Ticket] = pending{req.Target, now.Add(2 * time.Minute), submit}
		return r
	}
}

// SetAutoMerge binds a distinct consent handler. The operation is part of
// the target checked on ticket consumption and cannot become a one-shot merge.
func (s *Server) SetAutoMerge(handler func(context.Context, MergeTarget) (MergeResult, MergeSubmit)) {
	s.autoMerge = handler
}
