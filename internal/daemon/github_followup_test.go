package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/store"
)

type guardedPrompt struct {
	*offlineFollowup
	guard            *githubFollowup
	attempts, writes int
}

func (p *guardedPrompt) Prompt(ctx context.Context, _ string) (agent.Turn, error) {
	if !p.guard.allowToken(ctx) {
		p.t.Fatal("valid initial observation rejected")
	}
	p.source.revoked = true
	if p.guard.allowToken(ctx) {
		p.t.Fatal("lost authorization")
	}
	p.source.revoked = false
	p.source.ambiguous = true
	if p.guard.allowToken(ctx) {
		p.t.Fatal("ambiguous linkage")
	}
	p.source.ambiguous = false
	p.revision.TargetSHA = p.source.baseline
	p.attempts++
	if p.guard.allowToken(ctx) {
		p.writes++
	}
	return agent.Turn{StopReason: "end_turn"}, nil
}

func TestRewindDuringPrompt(t *testing.T) {
	t.Parallel()
	for _, purpose := range []string{"review", "repair"} {
		t.Run(purpose, func(t *testing.T) {
			d, r := reviewFixture(t)
			r.revision.TargetSHA = strings.Repeat("a", 40)
			if purpose == "repair" {
				r.revision.Verdict = "CHANGES_REQUESTED"
			}
			var peer *guardedPrompt
			d.follow = func(_ context.Context, run store.Task, kind, path string) (coder, error) {
				if kind != purpose || peer != nil {
					t.Fatal("unexpected launch")
				}
				f := &offlineFollowup{offlineTracking: r, run: run, ref: agent.Reference{Agent: run.Agent, Role: agent.Reviewer, Workspace: path, ID: "review-A"}}
				if kind == "repair" {
					f.restore = true
					f.ref = agent.Reference{Agent: run.Agent, Role: agent.Coder, Workspace: path, ID: "session-A", Options: map[string]string{"mode": "native"}}
				}
				peer = &guardedPrompt{offlineFollowup: f}
				peer.guard = &githubFollowup{coder: peer, d: d, run: run}
				return peer.guard, nil
			}
			reviewPass(t, d, "Blocked")
			if peer == nil || peer.attempts != 1 || peer.writes != 0 || peer.guard.allowToken(t.Context()) {
				t.Fatal("unexpected credential or write")
			}
		})
	}
}
