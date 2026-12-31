package daemon

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workspace"
)

type offlineTracking struct {
	*offlineCoder
	pending  int
	revision github.Revision
	ci       github.CI
}

func (r *offlineTracking) ObservePullRequest(_ context.Context, repo string, issue, pr, reviewer int64, target, branch string) (github.Revision, error) {
	if repo != "org/project" || issue != 42 || pr != 7 || reviewer != 23 || target != r.source.target || branch != "topic" {
		r.t.Fatal("wrong review identity or pull request")
	}
	if r.pending > 0 {
		r.pending--
		return github.Revision{}, github.ErrMergeabilityPending
	}
	rev := r.revision
	if rev.TargetSHA == "" {
		rev.TargetSHA = rev.BaseSHA
	}
	return rev, nil
}

func (r *offlineTracking) VerifyTarget(_ context.Context, _, baseline, previous, recorded, tip string) error {
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	advanced := previous == baseline && tip == first || previous == first && tip == second
	if baseline != r.source.baseline || recorded != baseline && recorded != tip || previous != tip && !advanced {
		return github.ErrReviewUncertain
	}
	return nil
}
func (r *offlineTracking) ObserveCI(_ context.Context, repo, head string) (github.CI, error) {
	if repo != "org/project" || head != r.source.pr.HeadSHA {
		r.t.Error("CI queried for the wrong revision")
	}
	return r.ci, nil
}

func reviewPass(t *testing.T, d dispatcher, phase string) Result {
	t.Helper()
	res, err := d.run(t.Context(), 0, Resume{})
	if err != nil || len(res) != 1 || res[0].Issue != 42 || res[0].PullRequest != 7 || res[0].Phase != phase {
		t.Fatalf("expected %s, got %+v %v", phase, res, err)
	}
	return res[0]
}

func reviewFixture(t *testing.T) (dispatcher, *offlineTracking) {
	t.Helper()
	d, c := acceptanceFixture(t, "release/1.5")
	seedReview(t.Context(), t, d, c)
	return trackingFixture(t, d, c)
}

func recordImplementation(ctx context.Context, t *testing.T, d dispatcher, c *offlineCoder, path string) store.Task {
	t.Helper()
	task, claimed, err := d.claimTask(ctx, 42)
	if err != nil || !claimed {
		t.Fatal(task, err)
	}
	task = publishedRun(ctx, t, d, c, task, path)
	task, err = d.db.Finish(ctx, task, store.Outcome{Branch: "topic", HeadSHA: c.source.pr.HeadSHA, PullRequest: 7})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// Stop after durable exit proof, before the implementation outcome.
func publishedRun(ctx context.Context, t *testing.T, d dispatcher, c *offlineCoder, task store.Task, path string) store.Task {
	t.Helper()
	var err error
	c.task, err = d.db.Begin(ctx, task, d.cfg.Coding.Agent, path, c.source.baseline, c.source.target)
	if err != nil {
		t.Fatal(err)
	}
	task, err = d.db.SaveSession(ctx, c.task, "session-A", map[string]string{"mode": "native"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = d.db.StartTurn(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.db.ConfirmExit(ctx, task); err != nil {
		t.Fatal(err)
	}
	return task
}

func ambiguousImplementation(t *testing.T, target string) (dispatcher, *offlineCoder, store.Task) {
	t.Helper()
	ctx := t.Context()
	d, c := acceptanceFixture(t, target)
	task, created, err := d.claimTask(ctx, 42)
	if err != nil || !created {
		t.Fatal(task, err)
	}
	task = publishedRun(ctx, t, d, c, task, publishedTree(ctx, t, d, c))
	task, err = d.db.Finish(ctx, task, store.Outcome{Reason: "ambiguous", Branch: "topic", HeadSHA: c.source.pr.HeadSHA})
	if err != nil || task.Reason != "ambiguous" {
		t.Fatal(task, err)
	}
	return d, c, task
}

func trackingFixture(t *testing.T, d dispatcher, c *offlineCoder) (dispatcher, *offlineTracking) {
	t.Helper()
	d.cfg.Execution.MaxRetries = 0
	d.cfg.CI.Mode = "required"

	r := &offlineTracking{offlineCoder: c,
		revision: github.Revision{HeadSHA: c.source.pr.HeadSHA, BaseSHA: c.source.baseline, IssueState: "open", OpenThreads: 1},
		ci:       github.CI{HeadSHA: c.source.pr.HeadSHA, State: "failed"}}
	d.remote = r
	d.follow = func(context.Context, store.Task, string, string) (coder, error) {
		t.Fatal("unexpected agent launch")
		return nil, nil
	}
	return d, r
}

type offlineFollowup struct {
	*offlineTracking
	run      store.Task
	ref      agent.Reference
	restore  bool
	closed   bool
	onRepair func()
}

func (p *offlineFollowup) Open(ctx context.Context, prior *agent.Reference, save func(context.Context, agent.Reference) error) (agent.Reference, error) {
	if p.restore {
		if !reflect.DeepEqual(prior, &p.ref) {
			p.t.Fatalf("wrong restored binding: %+v, want %+v", prior, p.ref)
		}
		return *prior, nil
	}
	if prior != nil {
		p.t.Fatal("unexpected prior session")
	}
	return p.ref, save(ctx, p.ref)
}

func (p *offlineFollowup) Close() error { p.closed = true; return nil }

func (p *offlineFollowup) Prompt(ctx context.Context, text string) (agent.Turn, error) {
	stored, err := p.observer.Task(ctx, p.run.ProjectID, p.run.Issue)
	if err != nil || stored.RunID != p.run.RunID || stored.RunWorkspace != p.ref.Workspace || stored.Agent != p.ref.Agent || stored.Turns != 1 || stored.SessionID != p.ref.ID || !maps.Equal(stored.Options, p.ref.Options) {
		p.t.Fatalf("session or turn not committed before prompt: %+v %v", stored, err)
	}
	if !strings.Contains(text, stored.HeadSHA) || !strings.Contains(text, "PR #7") || !strings.Contains(text, stored.Target) {
		p.t.Fatal("prompt lost the revision or target")
	}
	if p.ref.Role == agent.Reviewer {
		if stored.Phase != "RunningReview" || stored.ReviewSHA != stored.HeadSHA || !stored.Reviewed || !strings.Contains(text, "REQUEST_CHANGES") {
			p.t.Fatal("missing review reservation or instructions")
		}
		p.revision.Verdict = "CHANGES_REQUESTED"
		if stored.RepairRounds == 1 {
			p.revision.Verdict = "APPROVED"
		}
	} else {
		if stored.Phase != "Repairing" || stored.RepairRounds != 1 || !strings.Contains(text, "failed checks") || !strings.Contains(text, "review comments") {
			p.t.Fatal("expected one combined repair")
		}
		p.onRepair()
	}
	return agent.Turn{StopReason: "end_turn"}, nil
}

func (p *offlineFollowup) publishRepair() {
	path := p.ref.Workspace
	if err := os.WriteFile(filepath.Join(path, "change.txt"), []byte("repaired\n"), 0600); err != nil {
		p.t.Fatal(err)
	}
	acceptanceGit(p.t, path, "commit", "-am", "repair")
	head := acceptanceGit(p.t, path, "rev-parse", "HEAD")
	p.source.pr.HeadSHA = head
	p.revision.HeadSHA, p.revision.Verdict = head, ""
	p.ci = github.CI{HeadSHA: head, State: "pending"}
}

func TestOfflineCombinedRepair(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"resume", "fresh"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			d, c := acceptanceFixture(t, "release/1.5")
			c.after = (*offlineCoder).publish
			d.cfg.Review.Session = mode
			reviewPass(t, d, "Reviewing")
			d, r := trackingFixture(t, d, c)
			d.cfg.Repair.MaxRounds = 1
			initial := r.source.pr.HeadSHA
			r.revision.TargetSHA = strings.Repeat("a", 40)
			if mode == "resume" {
				task, err := d.db.Task(t.Context(), d.p.ID, 42)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = d.db.Transition(t.Context(), task, "Blocked", "uncertain", ""); err != nil {
					t.Fatal(err)
				}
				reviewPass(t, d, "Reviewing")
				saved, err := d.db.Task(t.Context(), d.p.ID, 42)
				if err != nil || saved.RunID != task.RunID || saved.Reviewed || saved.RepairRounds != 0 || saved.BaselineSHA != task.BaselineSHA || saved.Workspace != task.Workspace {
					t.Fatal(saved, err)
				}
			}
			var reviewPath string
			var peers []*offlineFollowup
			newPeer := func(run store.Task, purpose, path string) *offlineFollowup {
				if run.Workspace != r.task.Workspace || acceptanceGit(t, path, "rev-parse", "HEAD") != r.source.pr.HeadSHA {
					t.Fatal("lost original workspace or wrong checked-out head")
				}
				branch := acceptanceGit(t, path, "branch", "--show-current")
				p := &offlineFollowup{offlineTracking: r, run: run}
				switch len(peers) {
				case 0, 2:
					if reviewPath == "" {
						reviewPath = path
					}
					if purpose != "review" || path == run.Workspace || path != reviewPath || branch != "" {
						t.Fatal("expected independent detached review workspace")
					}
					p.ref = agent.Reference{Agent: d.cfg.Review.Agent, Role: agent.Reviewer, Workspace: path, ID: "review-A", Options: map[string]string{"mode": "review"}}
					if len(peers) == 2 {
						p.restore = mode == "resume"
						if !p.restore {
							p.ref.ID = "review-B"
						}
					}
				case 1:
					if purpose != "repair" || path != r.task.Workspace || branch != "topic" {
						t.Fatal("expected original Coder checkout")
					}
					p.ref = agent.Reference{Agent: r.task.Agent, Role: agent.Coder, Workspace: path, ID: "session-A", Options: map[string]string{"mode": "native"}}
					p.restore = true
					p.onRepair = p.publishRepair
				default:
					t.Fatal("duplicate agent run")
				}
				peers = append(peers, p)
				return p
			}
			d.follow = func(ctx context.Context, run store.Task, purpose, path string) (coder, error) {
				env, err := d.workspaceEnv(ctx, run, purpose, path, nil, nil)
				if err != nil || purpose == "review" && len(env) != 0 {
					t.Fatal("wrong role-specific Git environment", err)
				}
				if purpose == "repair" {
					checkCoderRoots(ctx, t, env, path, d.tree(run.Issue).Repository)
				}
				peer := newPeer(run, purpose, path)
				guard := &turnGuard{coder: peer, d: d, run: run}
				if purpose == "repair" {
					publish := peer.onRepair
					peer.onRepair = func() {
						if !guard.allowToken(ctx) {
							t.Fatal("repair push denied")
						}
						publish()
						if !guard.allowToken(ctx) {
							t.Fatal("reply after verified repair push denied")
						}
					}
				}
				return guard, nil
			}
			reviewPass(t, d, "Reviewing")
			if r.revision.Verdict != "CHANGES_REQUESTED" {
				t.Fatal("missing initial review")
			}
			r.revision.TargetSHA = strings.Repeat("b", 40)
			r.revision.BaseSHA = r.revision.TargetSHA
			repaired := reviewPass(t, d, "Reviewing")
			if repaired.Rounds != 1 || r.source.pr.HeadSHA == initial || repaired.Verdict != "" || repaired.CI != "" {
				t.Fatalf("repair retained stale evidence: %+v", repaired)
			}
			// Fail after AdvanceReview and before opening the new session.
			launch := d.follow
			d.follow = func(context.Context, store.Task, string, string) (coder, error) {
				return nil, errors.New("offline launch failure")
			}
			reviewPass(t, d, "Blocked")
			why := store.StartupLaunch
			if mode == "resume" {
				why = store.StartupResumeLaunch
			}
			retry := failedStartup(t, d.home, why)
			if acceptanceGit(t, reviewPath, "rev-parse", "HEAD") != retry.SHA {
				t.Fatal("expected advanced review tree")
			}
			d.cfg.Review.Session = "fresh"
			if mode == "fresh" {
				d.cfg.Review.Session = "resume"
			}
			rejectStartup(t, d, retry)
			d.cfg.Review.Session = mode
			d.follow = launch
			if out, err := d.run(t.Context(), 42, retry); err != nil || len(out) != 1 || out[0].Phase != "Reviewing" {
				t.Fatal(out, err)
			}
			rejectStartup(t, d, retry)
			for range 2 {
				waiting := reviewPass(t, d, "Reviewing")
				if waiting.Verdict != "APPROVED" || waiting.CI != "pending" {
					t.Fatal(waiting)
				}
			}
			// Exhaust one poll while waiting for CI, then recover within
			// the next poll without reserving a second review.
			d.cfg.Execution.MaxRetries = 1
			d.cfg.Execution.RetryInterval = time.Millisecond
			r.pending = 3
			r.ci.State = "passed"
			before := recoveryTask(t, d)
			reviewPass(t, d, "Reviewing")
			if after := recoveryTask(t, d); r.pending != 1 || after.Version != before.Version || !after.Reviewed {
				t.Fatal(after, r.pending)
			}
			for range 3 {
				ready := reviewPass(t, d, "AwaitingMerge")
				if ready.Rounds != 1 || ready.OpenThreads != 1 || ready.Verdict != "APPROVED" || ready.CI != "passed" {
					t.Fatal(ready)
				}
			}
			// A late failure on the approved revision must revoke readiness
			// without starting a second round beyond the configured limit.
			r.ci.State = "failed"
			if got := reviewPass(t, d, "Blocked"); got.Reason != "repair_limit" || got.Rounds != 1 {
				t.Fatal(got)
			}
			r.revision.Merged = true
			reviewPass(t, d, "Done")
			if len(peers) != 3 || r.starts != 1 || r.writes != 1 {
				t.Fatal("unexpected number of runs or PRs")
			}
			for _, peer := range peers {
				if !peer.closed {
					t.Fatal("agent still active while waiting")
				}
			}
		})
	}
}

func TestOfflineCIBlocks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, state, reason string }{
		{"stale", "passed", "head_changed"},
		{"unavailable", "infrastructure", "ci_infrastructure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, g, task := pollingTask(t)
			d.cfg.CI.Mode = "required"
			d.cfg.Execution.MaxRetries = 0
			g.ci.State = tc.state
			if tc.name == "stale" {
				g.ci.HeadSHA = task.BaselineSHA
			}
			for range 2 {
				got := reviewPass(t, d, "Blocked")
				if got.Reason != tc.reason || got.Rounds != 0 {
					t.Fatal(got)
				}
			}
		})
	}
}

func blockedReviewer(t *testing.T, reason string) (dispatcher, *offlineTracking, store.Task, agent.Reference) {
	t.Helper()
	d, r := reviewFixture(t)
	ctx := t.Context()
	d.cfg.Review.Session = "resume"
	task, err := d.db.Task(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	tree := d.tree(42)
	tree.Role = workspace.Review
	path, err := tree.ReviewPath(ctx, task.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	fixtureWorktree(ctx, t, tree.Repository, path, task.HeadSHA, "--detach")
	active, err := d.db.BeginRun(ctx, task, "review", d.cfg.Review.Agent, path)
	if err != nil {
		t.Fatal(err)
	}
	ref := agent.Reference{Agent: d.cfg.Review.Agent, Role: agent.Reviewer, Workspace: path, ID: "review-A", Options: map[string]string{"mode": "native"}}
	active, err = d.db.SaveSession(ctx, active, ref.ID, ref.Options)
	if err != nil {
		t.Fatal(err)
	}
	active, err = d.db.StartTurn(ctx, active)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.db.ConfirmExit(ctx, active); err != nil {
		t.Fatal(err)
	}
	var blocked store.Task
	if reason == store.ReviewStalled {
		blocked, err = d.db.StallReview(ctx, active, "existing")
	} else {
		blocked, err = d.db.EndRun(ctx, active, "", reason)
	}
	if err != nil {
		t.Fatal(err)
	}
	return d, r, blocked, ref
}

func TestResumeInterruptedReview(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, r, blocked, ref := blockedReviewer(t, "interrupted")
	task, path := blocked, ref.Workspace
	d = reopenPoll(t, d)
	if got := reviewPass(t, d, "Blocked"); got.InterruptedRun != blocked.RunID {
		t.Fatal(got)
	}
	reject := func(head string) {
		t.Helper()
		if _, err := d.resumeReview(ctx, 42, blocked.RunID, head); err == nil {
			t.Fatal("unexpected resume")
		}
	}
	if _, err := d.resumeReview(ctx, 42, blocked.RunID-1, task.HeadSHA); err == nil {
		t.Fatal("wrong run accepted")
	}
	reject(task.BaselineSHA)
	r.source.revoked = true
	reject(task.HeadSHA)
	r.source.revoked = false
	r.revision.BaseSHA = task.HeadSHA
	reject(task.HeadSHA)
	r.revision.BaseSHA = task.BaselineSHA
	for _, verdict := range []string{"APPROVED", "CHANGES_REQUESTED", "CONFLICT"} {
		r.revision.Verdict = verdict
		reject(task.HeadSHA)
	}
	r.revision.Verdict = ""
	r.revision.HeadSHA = task.BaselineSHA
	reject(task.HeadSHA)
	r.revision.HeadSHA = task.HeadSHA
	d.cfg.Review.Session = "fresh"
	reject(task.HeadSHA)
	d.cfg.Review.Session = "resume"
	var calls int
	d.follow = func(_ context.Context, run store.Task, purpose, dir string) (coder, error) {
		calls++
		if purpose != "review" || dir != path {
			t.Fatal("wrong run")
		}
		return &offlineFollowup{offlineTracking: r, run: run, ref: ref, restore: true}, nil
	}
	out, err := d.resumeReview(ctx, 42, blocked.RunID, task.HeadSHA)
	if err != nil || out.Phase != "Reviewing" || out.Rounds != 0 || calls != 1 {
		t.Fatal(out, err, calls)
	}
	reject(task.HeadSHA)
	if _, err := d.db.ResumeReview(ctx, blocked); err == nil {
		t.Fatal("stale reservation accepted")
	}
}

func TestBlockedTargetAdvanceGuards(t *testing.T) {
	t.Parallel()
	d, r := reviewFixture(t)
	ctx := t.Context()
	task, err := d.db.Task(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := d.db.Transition(ctx, task, "Blocked", "uncertain", "")
	if err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		results, pollErr := d.run(ctx, 42, Resume{})
		if pollErr != nil || len(results) != 1 || results[0].Phase != "Blocked" {
			t.Fatal(results, pollErr)
		}
		got := results[0]
		saved, err := d.db.Task(ctx, d.p.ID, 42)
		if err != nil || got.Reason != "uncertain" || saved.Version != blocked.Version || saved.RunID != task.RunID || saved.RepairRounds != 0 {
			t.Fatal(saved, err)
		}
	}
	check()
	r.revision.TargetSHA = strings.Repeat("a", 40)
	r.source.ambiguous = true
	check()
	r.source.ambiguous = false
	r.revision.HeadSHA = task.BaselineSHA
	check()
	r.revision.HeadSHA = task.HeadSHA
	r.revision.Verdict = "APPROVED"
	check()
	r.revision.Verdict = ""
	r.revision.TargetSHA = task.BaselineSHA
	check()

	// Confirmed loss of authority permanently closes the recovery path.
	r.revision.TargetSHA = strings.Repeat("a", 40)
	r.source.revoked = true
	for range 2 {
		got := reviewPass(t, d, "Blocked")
		saved := recoveryTask(t, d)
		if got.Reason != "authorization" || saved.Reason != got.Reason || saved.Version != blocked.Version+1 || saved.RunID != task.RunID || saved.RepairRounds != 0 {
			t.Fatal(got, saved)
		}
		r.source.revoked = false
	}
}

func TestTargetRewrittenBeforeReviewPrompt(t *testing.T) {
	t.Parallel()
	d, r := reviewFixture(t)
	r.revision.TargetSHA = strings.Repeat("a", 40)
	var peer *offlineFollowup
	d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
		if purpose != "review" || peer != nil {
			t.Fatal("unexpected writer or repeated launch")
		}
		// The branch rewinds to the original baseline after dispatch. Comparing
		// only with the implementation baseline would miss this rewrite.
		r.revision.TargetSHA = r.source.baseline
		peer = &offlineFollowup{offlineTracking: r, run: run, ref: agent.Reference{
			Agent: d.cfg.Review.Agent, Role: agent.Reviewer, Workspace: path, ID: "review-A",
		}}
		return peer, nil
	}
	for range 2 {
		got := reviewPass(t, d, "Blocked")
		saved := recoveryTask(t, d)
		if peer == nil || !peer.closed || got.Reason != "uncertain" || saved.Turns != 0 || saved.Reviewed || saved.RepairRounds != 0 || saved.RunID != peer.run.RunID {
			t.Fatal(got, saved)
		}
	}
}

func TestRepairAdmissionProjectsRerun(t *testing.T) {
	d, r := reviewFixture(t)
	r.revision.Verdict = "CHANGES_REQUESTED"
	r.ci.State = "passed"
	d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
		if purpose != "repair" || run.CIState != "passed" {
			t.Fatal(purpose, run.CIState)
		}
		r.ci.State = "failed"
		return &offlineFollowup{offlineTracking: r, run: run, restore: true,
			ref: agent.Reference{Agent: run.Agent, Role: agent.Coder, Workspace: path, ID: "session-A", Options: map[string]string{"mode": "native"}}}, nil
	}
	ctx := t.Context()
	var previous []store.StatusEvent
	for range 2 {
		result := reviewPass(t, d, "Blocked")
		if result.Reason != "uncertain" || result.Rounds != 0 {
			t.Fatal(result)
		}
		saved, err := d.db.Task(ctx, d.p.ID, 42)
		if err != nil || saved.Turns != 0 || saved.RepairRounds != 0 || saved.CIState != "passed" || saved.HeadSHA != r.ci.HeadSHA {
			t.Fatal(saved, err)
		}
		rows, err := store.ReadStatus(ctx, d.home, false, 42)
		if err != nil || len(rows) != 1 || rows[0].CIState != "failed" {
			t.Fatal(rows, err)
		}
		view, err := store.ReadDashboard(ctx, d.home, 42)
		if err != nil || len(view.Tasks) != 1 {
			t.Fatal(view, err)
		}
		task := view.Tasks[0]
		if task.CIState != "failed" || task.Review != "changes requested" || len(task.Events) != 3 || task.Events[0].Fact != "CI failed" || task.Events[1].Fact != "Coder ended" || task.Events[2].Fact != "Blocked" {
			t.Fatal(task)
		}
		if previous != nil && !reflect.DeepEqual(previous, task.Events) {
			t.Fatal("blocked poll changed recent events")
		}
		previous = task.Events
		// Blocked polls skip CI and must preserve the last verified observation.
		r.ci.State = "passed"
	}
}

type silentReview struct {
	*offlineFollowup
	completed func()
}

func (p *silentReview) Prompt(context.Context, string) (agent.Turn, error) {
	p.completed()
	return agent.Turn{StopReason: "end_turn"}, nil
}

func TestReviewProgress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		limit, want int
	}{
		{"unchanged", 10, 2}, {"smaller limit", 1, 1}, {"new evidence", 10, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, r := reviewFixture(t)
			d.cfg.Execution.MaxTurns = tc.limit
			d.cfg.Review.Session = "resume"
			r.revision.ReviewInputs = "a b"
			turns, starts := 0, 0
			d.follow = func(_ context.Context, run store.Task, _ string, path string) (coder, error) {
				starts++
				peer := &offlineFollowup{offlineTracking: r, run: run, restore: starts > 1, ref: agent.Reference{Role: agent.Reviewer, Agent: run.Agent, Workspace: path, ID: "review-A", Options: map[string]string{"mode": "native"}}}
				return &silentReview{peer, func() {
					turns++
					r.revision.ReviewInputs = "b a b"
					if tc.name == "new evidence" && turns == 2 {
						r.revision.ReviewInputs = "c"
					}
				}}, nil
			}
			if got := reviewPass(t, d, "Blocked"); got.Reason != store.ReviewStalled || turns != tc.want || got.Rounds != 0 {
				t.Fatal(got, turns)
			}
			// Exercise each recovery path once. The configured cap only needs
			// the initial run, while the other cases reopen the persisted block.
			if tc.limit == 1 {
				return
			}
			d = reopenPoll(t, d)
			blocked := recoveryTask(t, d)
			resume := func() error { _, err := d.resumeReview(t.Context(), 42, blocked.RunID, blocked.HeadSHA); return err }
			if tc.name == "unchanged" {
				r.revision.ReviewInputs = "d"
				r.revision.Verdict = "APPROVED"
				if resume() == nil {
					t.Fatal("late verdict ignored")
				}
				reviewPass(t, d, "Reviewing")
				if starts != 1 {
					t.Fatal("duplicated review")
				}
				return
			}
			if got := reviewPass(t, d, "Blocked"); got.Reason != store.ReviewStalled {
				t.Fatal(got)
			}
			if resume() == nil {
				t.Fatal("replayed inputs")
			}
			r.revision.ReviewInputs = "d"
			r.revision.HeadSHA = blocked.BaselineSHA
			if resume() == nil {
				t.Fatal("stale revision")
			}
			r.revision.HeadSHA = blocked.HeadSHA
			if err := resume(); err != nil {
				t.Fatal(err)
			}
			if resume() == nil || starts != 2 || turns != tc.want+1 {
				t.Fatal("duplicate resume", starts, turns)
			}
			blocked = recoveryTask(t, d)
			if resume() == nil || blocked.RepairRounds != 0 {
				t.Fatal("reused prior evidence")
			}
		})
	}
}

func TestLegacyReviewContinuation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, r, old, ref := blockedReviewer(t, store.MissingReview)
	r.revision.ReviewInputs = "existing prior"
	resume := func() (Result, error) { return d.resumeReview(ctx, 42, old.RunID, old.HeadSHA) }
	if got, err := resume(); err != nil || got.Reason != "review_baseline_recorded" {
		t.Fatal(got, err)
	}
	d = reopenPoll(t, d)
	if got := reviewPass(t, d, "Blocked"); got.Reason != store.MissingReview {
		t.Fatal(got)
	}
	r.revision.ReviewInputs = "prior existing prior"
	if _, err := resume(); err == nil {
		t.Fatal("historical evidence authorized a resume")
	}
	r.revision.ReviewInputs = "prior new"
	starts := 0
	d.follow = func(_ context.Context, run store.Task, _ string, _ string) (coder, error) {
		starts++
		return &offlineFollowup{offlineTracking: r, run: run, restore: true, ref: ref}, nil
	}
	if got, err := resume(); err != nil || got.Phase != "Reviewing" || got.Rounds != 0 {
		t.Fatal(got, err)
	}
	if _, err := resume(); err == nil || starts != 1 {
		t.Fatal("replayed legacy resume")
	}
	history, err := store.ReadHistory(ctx, d.home, 42, 2)
	if err != nil || len(history) != 2 || history[0].Turns != 1 || history[1].ID != old.RunID || history[1].Reason != store.MissingReview {
		t.Fatal(history, err)
	}
}

type lateReview struct {
	*offlineTracking
	reads, deliver int
	verdict        string
}

func (r *lateReview) ObservePullRequest(ctx context.Context, repo string, issue, pr, reviewer int64, target, branch string) (github.Revision, error) {
	r.reads++
	if r.reads == r.deliver {
		r.revision.Verdict = r.verdict
	}
	return r.offlineTracking.ObservePullRequest(ctx, repo, issue, pr, reviewer, target, branch)
}

func TestVerdictAfterReviewReservation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, verdict string
		read          int
	}{
		{"before launch", "APPROVED", 2}, {"after restore", "CHANGES_REQUESTED", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, r, old, ref := blockedReviewer(t, store.ReviewStalled)
			r.revision.ReviewInputs = "new"
			d.remote = &lateReview{offlineTracking: r, deliver: tc.read, verdict: tc.verdict}
			starts := 0
			d.follow = func(_ context.Context, run store.Task, _ string, _ string) (coder, error) {
				starts++
				return &silentReview{&offlineFollowup{offlineTracking: r, run: run, restore: true, ref: ref}, func() { t.Fatal("sent a prompt after a native verdict") }}, nil
			}
			got, err := d.resumeReview(t.Context(), 42, old.RunID, old.HeadSHA)
			if err != nil || got.Phase != "Reviewing" || got.Rounds != 0 || starts != tc.read-2 {
				t.Fatal(got, err, starts)
			}
			current := recoveryTask(t, reopenPoll(t, d))
			if current.RunID <= old.RunID || current.Turns != 0 || !current.Reviewed || current.Phase != "Reviewing" {
				t.Fatal(current)
			}
			if _, err := d.resumeReview(t.Context(), 42, old.RunID, old.HeadSHA); err == nil {
				t.Fatal("reused reservation")
			}
		})
	}
}
