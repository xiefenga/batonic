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

type guardedPrompt struct {
	*offlineFollowup
	guard            *turnGuard
	attempts, writes int
}

func (p *guardedPrompt) Prompt(ctx context.Context, _ string) (agent.Turn, error) {
	if !p.guard.allowToken(ctx) {
		p.t.Fatal("valid initial observation rejected")
	}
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
				peer.guard = &turnGuard{coder: peer, d: d, run: run}
				return peer.guard, nil
			}
			reviewPass(t, d, "Blocked")
			if peer == nil || peer.attempts != 1 || peer.writes != 0 || peer.guard.allowToken(t.Context()) {
				t.Fatal("unexpected credential or write")
			}
		})
	}
}

type reopeningPull struct {
	*gates
	reads    int
	cancel   context.CancelFunc
	fallback bool
}

func (r *reopeningPull) ObservePullRequest(ctx context.Context, repo string, issue, pr, reviewer int64, target, branch string) (github.Revision, error) {
	r.reads++
	if r.fallback && r.reads == 1 {
		return github.Revision{}, github.ErrReviewUncertain
	}
	if r.reads == 1 || r.fallback && r.reads == 2 {
		if r.cancel != nil {
			r.cancel()
		}
		return github.Revision{IssueState: "CLOSED"}, github.ErrMergeabilityPending
	}
	return r.gates.ObservePullRequest(ctx, repo, issue, pr, reviewer, target, branch)
}

func TestClosedIssueStopsMergeabilityRetry(t *testing.T) {
	t.Parallel()
	d, g, task := pollingTask(t)
	ctx := t.Context()
	run, err := d.db.BeginRun(ctx, task, "review", d.cfg.Review.Agent, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run, err = d.db.SaveSession(ctx, run, "review-A", nil)
	if err != nil {
		t.Fatal(err)
	}
	run, err = d.db.StartTurn(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	g.r.Verdict = ""
	remote := &reopeningPull{gates: g}
	d.remote = remote
	d.cfg.Execution.MaxRetries = 1
	d.cfg.Execution.RetryInterval = time.Millisecond
	guard := &turnGuard{d: d, run: run}
	guard.turn.Store(&run)
	for _, state := range []string{"closed", "reopened"} {
		if guard.allowToken(ctx) || remote.reads != 1 {
			t.Fatal(state, "retried or authorized after closure", remote.reads)
		}
	}
	saved, err := d.db.Task(ctx, run.ProjectID, run.Issue)
	if err != nil || !saved.Revoked {
		t.Fatal(saved, err)
	}
}

func TestClosedIssueStopsPollRetry(t *testing.T) {
	t.Parallel()
	d, g, _ := pollingTask(t)
	remote := &reopeningPull{gates: g}
	d.remote = remote
	d.cfg.Execution.MaxRetries = 1
	d.cfg.Execution.RetryInterval = time.Millisecond
	for range 2 {
		if got := reviewPass(t, d, "Blocked"); got.Reason != "authorization" {
			t.Fatal(got)
		}
	}
	if remote.reads != 2 {
		t.Fatal("unexpected retry", remote.reads)
	}
}

func TestCancelledClosureWhileTracking(t *testing.T) {
	t.Parallel()
	d, g, task := pollingTask(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var err error
	task, err = d.db.Transition(ctx, task, "Blocked", "uncertain", "")
	if err != nil {
		t.Fatal(err)
	}
	d.remote = &reopeningPull{gates: g, cancel: cancel}
	if got, err := d.track(ctx, task, 0); err != nil || got.Reason != "authorization" || ctx.Err() == nil {
		t.Fatal(got, err)
	}
	for range 2 {
		if got := reviewPass(t, d, "Blocked"); got.Reason != "authorization" {
			t.Fatal(got)
		}
	}
}
