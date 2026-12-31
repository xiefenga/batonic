package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
)

type submissionPeer struct {
	*offlineFollowup
	guard                  *turnGuard
	mode                   string
	prompts, reads, writes int
}

func (p *submissionPeer) ObservePullRequest(ctx context.Context, repo string, issue, pr, reviewer int64, target, branch string) (github.Revision, error) {
	r, err := p.offlineTracking.ObservePullRequest(ctx, repo, issue, pr, reviewer, target, branch)
	r.ReviewObserved = true
	if p.prompts > 0 {
		p.reads++
		if p.mode == "late" && p.reads == 2 || p.mode == "retry" && p.prompts == 2 || p.mode == "second" && p.prompts == 3 {
			r.Verdict = "APPROVED"
		}
		if p.mode == "stale" && p.reads == 2 {
			r.HeadSHA = r.BaseSHA
		}
		if p.mode == "incomplete" {
			r.ReviewObserved = false
		}
	}
	return r, err
}

func (p *submissionPeer) Prompt(ctx context.Context, text string) (agent.Turn, error) {
	p.prompts++
	if p.mode == "second" && p.prompts == 1 {
		return agent.Turn{StopReason: "end_turn"}, nil
	}
	if p.mode == "second" && p.prompts == 2 {
		p.reads = 0
		if strings.Contains(text, "outstanding submission") {
			p.t.Fatal("premature focused retry")
		}
	} else if p.prompts > 1 && (p.reads < 2 || !strings.Contains(text, "outstanding submission") || !strings.Contains(text, p.run.HeadSHA) || strings.Contains(text, "full diff")) {
		p.t.Fatal("unsafe continuation", text)
	}
	release := p.guard.beginSubmission(ctx)
	if release == nil {
		p.t.Fatal("missing attempt")
	}
	if p.mode == "late" || p.mode == "timeout" || p.mode == "agent_timeout" || p.mode == "retry" && p.prompts == 2 || p.mode == "second" && p.prompts == 3 {
		if !release(ctx) || release(ctx) || p.guard.beginSubmission(ctx) != nil {
			p.t.Fatal("missing or duplicate release")
		}
		p.writes++
		if p.mode == "agent_timeout" {
			return agent.Turn{}, context.DeadlineExceeded
		}
	}
	return agent.Turn{StopReason: "end_turn"}, nil
}

func TestSubmissionRecovery(t *testing.T) {
	for _, tc := range []struct {
		mode, reason    string
		prompts, writes int
	}{
		{"retry", "", 2, 1}, {"second", "", 3, 1}, {"late", "", 1, 1}, {"timeout", "review_submission_uncertain", 1, 1}, {"agent_timeout", "review_submission_uncertain", 1, 1},
		{"stale", "head_changed", 1, 0}, {"incomplete", "review_submission_uncertain", 1, 0},
		{"limit", "review_submission_limit", 3, 0}, {"configured", "review_submission_limit", 2, 0}, {"disabled", "review_submission_limit", 1, 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			d, r := reviewFixture(t)
			d.cfg.Execution.MaxTurns = 10
			d.cfg.Execution.MaxRetries = 4
			d.cfg.Execution.RetryInterval = time.Millisecond
			if tc.mode == "configured" {
				d.cfg.Execution.MaxTurns = 2
			}
			if tc.mode == "disabled" {
				d.cfg.Execution.MaxRetries = 0
			}
			peer := &submissionPeer{offlineFollowup: &offlineFollowup{offlineTracking: r}, mode: tc.mode}
			d.remote = peer
			d.follow = func(_ context.Context, run store.Task, kind, path string) (coder, error) {
				if peer.guard != nil || kind != "review" {
					t.Fatal("duplicate launch")
				}
				peer.run = run
				peer.ref = agent.Reference{Agent: run.Agent, Role: agent.Reviewer, ID: "review-A", Workspace: path}
				peer.guard = &turnGuard{d: d, run: run, coder: peer}
				return peer.guard, nil
			}
			phase := "Blocked"
			if tc.reason == "" {
				phase = "Reviewing"
			}
			got := reviewPass(t, d, phase)
			if got.Reason != tc.reason || got.Rounds != 0 || peer.prompts != tc.prompts || peer.writes != tc.writes || !peer.closed {
				t.Fatal(got, peer.prompts, peer.writes)
			}
			d = reopenPoll(t, d)
			task := recoveryTask(t, d)
			sub, err := d.db.ReviewSubmission(t.Context(), task, d.p.ReviewerID)
			ordinary := 1
			if tc.mode == "second" {
				ordinary = 2
			}
			if err != nil || sub.Turns != tc.prompts || sub.Retries != tc.prompts-ordinary || sub.Possible != (tc.writes == 1) || task.SessionID != peer.ref.ID {
				t.Fatal(sub, task, err)
			}
			if tc.mode == "timeout" || tc.mode == "limit" {
				if after := reviewPass(t, d, "Blocked"); after.Reason != tc.reason {
					t.Fatal(after)
				}
				r.revision.Verdict = "APPROVED"
				if after := reviewPass(t, d, "Reviewing"); after.Rounds != 0 || peer.prompts != tc.prompts {
					t.Fatal(after)
				}
			}
		})
	}
}
