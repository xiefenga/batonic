package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
)

type syncTracking struct{ *offlineTracking }

func (r syncTracking) VerifyTarget(ctx context.Context, _, base, previous, recorded, tip string) error {
	if base != r.source.baseline || recorded != base || tip != r.revision.TargetSHA || previous != base && previous != tip && previous != fixtureGit(ctx, r.t, r.remote, "rev-parse", tip+"^") {
		return github.ErrReviewUncertain
	}
	return nil
}

type syncPeer struct{ *offlineFollowup }

func (p syncPeer) Prompt(ctx context.Context, text string) (agent.Turn, error) {
	if !strings.Contains(text, p.run.SyncTarget) || !strings.Contains(text, p.run.HeadSHA) || strings.Contains(text, "Read the failed checks") != p.run.SyncCombined || strings.Contains(text, "review comments") != p.run.SyncCombined {
		p.t.Fatal(text)
	}
	fixtureGit(ctx, p.t, p.run.Workspace, "merge", "--no-ff", "--no-edit", p.run.SyncTarget)
	return agent.Turn{StopReason: "end_turn"}, nil
}

func TestTargetSync(t *testing.T) {
	for _, mode := range []string{"approved", "combined", "dirty", "exhausted", "stale", "lost-response", "late-push", "revoked", "drift"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d, c := acceptanceFixture(t, "main")
			task := seedReview(ctx, t, d, c)
			d, r := trackingFixture(t, d, c)
			d.remote = syncTracking{r}
			target := advanceRemote(t, c.remote, task.BaselineSHA)
			r.revision.TargetSHA, r.revision.Conflict, r.revision.Verdict = target, true, "APPROVED"
			r.ci.State = "passed"
			want := 0
			d.cfg.Repair.MaxRounds = 1
			switch mode {
			case "approved":
				if _, err := d.db.Transition(ctx, task, "Blocked", "merge_conflict", "open"); err != nil {
					t.Fatal(err)
				}
			case "combined", "exhausted":
				r.revision.Verdict, r.ci.State = "CHANGES_REQUESTED", "failed"
				want = 1
				if mode == "exhausted" {
					d.cfg.Repair.MaxRounds = 0
					want = 0
				}
			case "dirty":
				if err := os.WriteFile(filepath.Join(task.Workspace, "mine"), []byte("preserve"), 0600); err != nil {
					t.Fatal(err)
				}
			case "stale":
				r.revision.HeadSHA = strings.Repeat("a", 40)
			case "revoked":
				r.source.revoked = true
			}
			var peer *offlineFollowup
			pushes := 0
			var late string
			publish := func(head string) {
				r.source.pr.HeadSHA = head
				r.revision.HeadSHA, r.revision.Verdict, r.revision.Conflict = head, "", false
				r.ci = github.CI{HeadSHA: head, State: "pending"}
			}
			d.follow = func(ctx context.Context, run store.Task, purpose, path string) (coder, error) {
				if peer != nil || purpose != "repair" || run.SyncTarget != target {
					t.Fatal("unexpected writer")
				}
				if _, err := d.workspaceEnv(ctx, run, purpose, path, nil, func(dir, ref string) error { return c.fetchCommand(ctx, dir, "main", ref).Run() }); err != nil {
					t.Fatal(err)
				}
				peer = &offlineFollowup{offlineTracking: r, run: run, restore: true, ref: agent.Reference{Agent: run.Agent, Role: agent.Coder, Workspace: path, ID: "session-A", Options: map[string]string{"mode": "native"}}}
				if mode == "drift" && target == r.revision.TargetSHA {
					tree := fixtureGit(ctx, t, c.remote, "rev-parse", target+"^{tree}")
					r.revision.TargetSHA = fixtureGit(ctx, t, c.remote, "commit-tree", tree, "-p", target, "-m", "drift")
					fixtureGit(ctx, t, c.remote, "update-ref", "refs/heads/main", r.revision.TargetSHA, target)
				}
				return syncPeer{peer}, nil
			}
			d.pushSync = func(ctx context.Context, run store.Task, sha string, allow func(context.Context) bool) error {
				if !peer.closed || !allow(ctx) || run.Branch != "topic" {
					t.Fatal("unsafe push")
				}
				pushes++
				if mode == "late-push" {
					late = sha
					return errors.New("timeout")
				}
				publish(sha)
				if mode == "lost-response" {
					return errors.New("timeout")
				}
				return nil
			}
			switch mode {
			case "dirty", "stale", "exhausted", "revoked", "drift":
				reviewPass(t, d, "Blocked")
				if pushes != 0 || peer != nil && mode != "drift" {
					t.Fatal("unsafe sync")
				}
				if mode == "drift" {
					if peer == nil || !peer.closed {
						t.Fatal("original writer did not exit")
					}
					peer = nil
					target = r.revision.TargetSHA
					mode = "refreshed"
					reviewPass(t, d, "Reviewing")
					if pushes != 1 {
						t.Fatal("did not refresh target")
					}
				}
				if mode == "dirty" {
					if data, err := os.ReadFile(filepath.Join(task.Workspace, "mine")); err != nil || string(data) != "preserve" {
						t.Fatal("lost edits")
					}
				}
				return
			case "late-push":
				reviewPass(t, d, "Blocked")
				if late == "" {
					t.Fatal("no attempted push")
				}
				publish(late)
			}
			reviewPass(t, d, "Reviewing")
			next, err := d.db.Task(ctx, d.p.ID, 42)
			if err != nil || next.HeadSHA == task.HeadSHA || next.HeadSHA != r.revision.HeadSHA || next.Reviewed || next.CIState == "passed" || next.RepairRounds != want || pushes != 1 {
				t.Fatal(next, err, pushes)
			}
		})
	}
}
