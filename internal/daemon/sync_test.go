package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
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
	for _, mode := range []string{"launcher", "retarget", "approved", "combined", "dirty", "exhausted", "stale", "lost-response", "late-push", "revoked", "drift"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d, c := acceptanceFixture(t, "main")
			task := seedReview(ctx, t, d, c)
			d, r := trackingFixture(t, d, c)
			d.remote = syncTracking{r}
			target := advanceRemote(t, c.remote, task.BaselineSHA)
			r.revision.TargetSHA, r.revision.Conflict, r.revision.Verdict, r.revision.IssueState = target, true, "APPROVED", "OPEN"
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
			case "retarget":
				r.source.issue.Body = "Target branch: other"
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
				if mode == "launcher" {
					return nil, agent.ErrInitializationStopped
				}
				if peer != nil || purpose != "repair" || run.SyncTarget != target {
					t.Fatal("unexpected writer")
				}
				if mode == "approved" {
					guard := turnGuard{d: d, run: run}
					if ok, write := guard.githubAccess(ctx, purpose, true, true); !ok || write {
						t.Fatal("supervised fetch denied or marked writable")
					}
					guard.turn.Store(&run)
					if ok, write := guard.githubAccess(ctx, purpose, true, false); ok || write {
						t.Fatal("personal token available during sync prompt")
					}
					if ok, write := guard.githubAccess(ctx, purpose, false, false); !ok || write {
						t.Fatal("expected read-only App token")
					}
					guard.turn.Store(nil)
					if ok, _ := guard.githubAccess(ctx, purpose, true, false); ok {
						t.Fatal("personal token available after sync prompt")
					}
					if diff, e := d.localDiff(ctx, run); e != nil || diff != "git diff "+task.BaselineSHA+" "+task.HeadSHA {
						t.Fatal(diff, e)
					}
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
			case "launcher", "retarget":
				got := reviewPass(t, d, "Blocked")
				blocked := recoveryTask(t, d)
				wantReason := store.StartupResumeLaunch
				if mode == "retarget" {
					wantReason = "base_changed"
				}
				if step := d.retryStep(ctx, blocked); got.Reason != wantReason || step != "" || pushes != 0 || blocked.RepairRounds != 0 {
					t.Fatal(got, step)
				}
				return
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
			diff, err := d.localDiff(ctx, next)
			if err != nil || diff != "git diff "+target+" "+next.HeadSHA || next.BaselineSHA != task.BaselineSHA || !strings.Contains(localPrompt(next, diff), diff) {
				t.Fatal("incorrect review base after sync", diff, err)
			}
			next.HeadSHA = task.HeadSHA
			if _, err := d.localDiff(ctx, next); err == nil {
				t.Fatal("accepted head without synced target")
			}
		})
	}
}

func TestBlockedConflictRevocation(t *testing.T) {
	for _, mode := range []string{"closed", "trigger"} {
		t.Run(mode, func(t *testing.T) {
			d, g, task := pollingTask(t)
			if _, err := d.db.Transition(t.Context(), task, "Blocked", "merge_conflict", "open"); err != nil {
				t.Fatal(err)
			}
			g.r.Conflict = true
			if mode == "closed" {
				g.r.IssueState = "CLOSED"
			} else {
				d.remote = &flakyRevision{gates: g, failures: []error{platform.ErrTriggerRevoked}}
			}
			if got := reviewPass(t, d, "Blocked"); got.Reason != "authorization" {
				t.Fatal(got)
			}
			g.r.IssueState = "OPEN"
			if got := reviewPass(t, d, "Blocked"); got.Reason != "authorization" || recoveryTask(t, d).RunID != task.RunID {
				t.Fatal(got)
			}
		})
	}
}

type limitedSyncCI struct {
	syncTracking
	reads   int
	failure error
}

func (l *limitedSyncCI) ObserveCI(context.Context, string, string, string) (platform.CI, error) {
	l.reads++
	return platform.CI{}, l.failure
}

func TestSyncCIDeadline(t *testing.T) {
	for _, phase := range []string{"Reviewing", "Blocked"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			d, r := reviewFixture(t)
			task := recoveryTask(t, d)
			if phase == "Blocked" {
				var err error
				task, err = d.db.Transition(ctx, task, "Blocked", "merge_conflict", "open")
				if err != nil {
					t.Fatal(err)
				}
			}
			r.revision.TargetSHA, r.revision.Conflict, r.revision.Verdict = strings.Repeat("a", 40), true, "APPROVED"
			now := time.Unix(1700000000, 0)
			remote := &limitedSyncCI{syncTracking: syncTracking{r}, failure: platform.WithRetryHint(platform.ErrRateLimit, http.Header{"Retry-After": {"600"}}, now)}
			d.remote = remote
			d.cfg.Execution.MaxRetries = 1
			d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
			s := newScheduler(1)
			s.now = func() time.Time { return now }
			for range 2 {
				if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
					t.Fatal(err)
				}
			}
			saved, err := d.db.ReadRetry(ctx, taskRetry(task))
			if err != nil || remote.reads != 1 || saved.Stage != "ci" || saved.Attempt != 1 || saved.Reason != "rate_limit" || !saved.Due.Equal(now.Add(10*time.Minute)) {
				t.Fatal(remote.reads, saved, err)
			}
		})
	}
}

type unavailableSyncBranch struct{ source }

func (unavailableSyncBranch) DefaultBranch(context.Context, string) (string, error) {
	return "", platform.HTTPFailure(http.StatusServiceUnavailable, nil)
}

func TestSyncTriggerRetry(t *testing.T) {
	for _, phase := range []string{"Reviewing", "Blocked"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			d, r := reviewFixture(t)
			task := recoveryTask(t, d)
			if phase == "Blocked" {
				var err error
				task, err = d.db.Transition(ctx, task, "Blocked", "merge_conflict", "open")
				if err != nil {
					t.Fatal(err)
				}
			}
			r.revision.TargetSHA, r.revision.Conflict = strings.Repeat("a", 40), true
			d.remote = syncTracking{r}
			d.cfg.Execution.MaxRetries = 2
			now := time.Unix(1700000000, 0)
			limited := platform.WithRetryHint(platform.ErrRateLimit, http.Header{"Retry-After": {"600"}}, now)
			src := d.source
			d.source = failedAuthority{src, limited}
			d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
			s := newScheduler(1)
			s.now = func() time.Time { return now }
			for attempt := 1; attempt <= 2; attempt++ {
				if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
					t.Fatal(err)
				}
				saved, err := d.db.ReadRetry(ctx, taskRetry(task))
				if err != nil || saved.Stage != "trigger" || saved.Attempt != attempt || !saved.Due.After(now) || attempt == 1 && !saved.Due.Equal(now.Add(10*time.Minute)) {
					t.Fatal(saved, err)
				}
				if got := recoveryTask(t, d); got.Version != task.Version || got.RepairRounds != task.RepairRounds || got.RunID != task.RunID {
					t.Fatal(got)
				}
				now = saved.Due
				d.source = unavailableSyncBranch{src}
			}
			d.source = failedAuthority{src, nil}
			if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
				t.Fatal(err)
			}
			if got := recoveryTask(t, d); got.Reason != "authorization" || got.RunID != task.RunID {
				t.Fatal(got)
			}
		})
	}
}
