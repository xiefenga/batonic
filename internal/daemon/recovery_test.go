package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

func reopenPoll(t *testing.T, d dispatcher) dispatcher {
	t.Helper()
	db, err := store.Open(t.Context(), d.home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	d.db = db
	return d
}

func recoveryTask(t *testing.T, d dispatcher) store.Task {
	t.Helper()
	task, err := d.db.Task(t.Context(), d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

type pushedSource struct {
	*offlineSource
	sha string
}

func (p pushedSource) BranchSHA(ctx context.Context, repo, branch string) (string, error) {
	if branch == "topic" {
		return p.sha, nil
	}
	return p.offlineSource.BranchSHA(ctx, repo, branch)
}

func TestCrashDuringImplementation(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"claim", "creation", "push", "dirty", "missing", "unknown", "merged", "stale", "ambiguous", "missing session"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d, c := acceptanceFixture(t, "main")
			task, created, err := d.db.Claim(ctx, d.p.ID, 42)
			if err != nil || !created {
				t.Fatal(err)
			}
			c.after = (*offlineCoder).publish
			switch mode {
			case "claim":
				reviewPass(t, reopenPoll(t, d), "Reviewing")
				if c.starts != 1 || c.writes != 1 {
					t.Fatal(c.starts, c.writes)
				}
				return
			case "unknown", "missing session":
				path := publishedTree(ctx, t, d, c)
				task, err = d.db.Begin(ctx, task, d.cfg.Coding.Agent, path, c.source.baseline, "main")
				if err != nil {
					t.Fatal(err)
				}
				if mode == "unknown" {
					task, err = d.db.SaveSession(ctx, task, "session-A", nil)
					if err != nil {
						t.Fatal(err)
					}
					task, err = d.db.StartTurn(ctx, task)
					if err != nil {
						t.Fatal(err)
					}
				} else if err = d.db.ConfirmExit(ctx, task); err != nil {
					t.Fatal(err)
				}
			case "creation":
				if out := d.implement(ctx, c.source.issue, &task); out.PullRequest != 7 {
					t.Fatal(out)
				}
				if c.starts != 1 || c.writes != 1 {
					t.Fatal(c.starts, c.writes)
				}
			default:
				task = publishedRun(ctx, t, d, c, task, publishedTree(ctx, t, d, c))
			}
			starts, writes := c.starts, c.writes
			pr := c.source.pr
			g := &gates{r: platform.Revision{HeadSHA: pr.HeadSHA, BaseSHA: task.BaselineSHA, IssueState: "OPEN"}, ci: platform.CI{HeadSHA: pr.HeadSHA, State: "pending"}}
			d.remote = g
			d.cfg.CI.Mode = "required"
			d = reopenPoll(t, d)
			want := "Reviewing"
			switch mode {
			case "stale":
				if _, err = d.db.SetControls(ctx, task, true, false); err != nil {
					t.Fatal(err)
				}
				if _, err = d.reconcile(ctx, task, store.Recovery{Role: "Coder"}); !errors.Is(err, store.ErrStale) {
					t.Fatal(err)
				}
				return
			case "push", "ambiguous":
				c.source.pr = nil
				c.source.ambiguous = mode == "ambiguous"
				d.source = pushedSource{c.source, pr.HeadSHA}
			case "dirty":
				if err = os.WriteFile(filepath.Join(task.Workspace, "keep"), []byte("work"), 0600); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if err = os.Rename(task.Workspace, task.Workspace+"-saved"); err != nil {
					t.Fatal(err)
				}
			case "merged":
				g.r.Merged, g.r.MergedByType, g.r.IssueState = true, "User", "CLOSED"
				c.source.revoked = true
				want = "Done"
			case "unknown":
				want = "Blocked"
			}
			if mode == "push" || mode == "ambiguous" || mode == "missing" || mode == "dirty" || mode == "missing session" {
				res, err := d.run(ctx, 42, Resume{})
				saved := recoveryTask(t, d)
				if err != nil || len(res) != 1 || saved.Phase != "Blocked" || saved.PullRequest != 0 {
					t.Fatal(res, saved, err)
				}
				if mode == "push" || mode == "ambiguous" {
					if saved.HeadSHA != pr.HeadSHA || saved.Branch != "topic" {
						t.Fatal(saved)
					}
					c.source.pr, c.source.ambiguous = pr, false
				} else {
					if mode == "dirty" {
						if data, err := os.ReadFile(filepath.Join(task.Workspace, "keep")); err != nil || string(data) != "work" {
							t.Fatal(err)
						}
					}
					if mode == "missing" {
						if _, err := os.Stat(task.Workspace); !os.IsNotExist(err) {
							t.Fatal(err)
						}
					}
					if mode == "missing session" && saved.Reason != "session" {
						t.Fatal(saved)
					}
					return
				}
			}
			got := reviewPass(t, d, want)
			saved := recoveryTask(t, d)
			if saved.HeadSHA != pr.HeadSHA || saved.RunID != task.RunID || c.starts != starts || c.writes != writes || saved.RepairRounds != 0 {
				t.Fatal(saved)
			}
			if mode != "merged" && saved.CIState != "pending" {
				t.Fatal(saved)
			}
			if mode == "unknown" {
				if got.Reason != terminationUnconfirmed {
					t.Fatal(got)
				}
				reviewPass(t, d, "Blocked")
				if recoveryTask(t, d).Version != saved.Version {
					t.Fatal("replay mutated task")
				}
				g.r.Merged, g.r.MergedByType = true, "User"
				reviewPass(t, d, "Done")
				if _, err := os.Stat(task.Workspace); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestCrashDuringFollowup(t *testing.T) {
	t.Parallel()
	for name, action := range map[string]workflow.Action{"review": workflow.Review, "repair": workflow.Repair, "late repair": workflow.Repair, "interrupted review": workflow.Review, "interrupted repair": workflow.Repair} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, r := reviewFixture(t)
			ctx := t.Context()
			task := recoveryTask(t, d)
			f, why := d.plan(ctx, task, action, true)
			if why != "" || !f.prepare(ctx, task) {
				t.Fatal(why)
			}
			active, err := d.db.BeginRun(ctx, task, f.purpose, f.name, f.path)
			if err != nil {
				t.Fatal(err)
			}
			id, options := "review-A", map[string]string{}
			if action == workflow.Repair {
				id, options = "session-A", task.Options
			}
			active, err = d.db.SaveSession(ctx, active, id, options)
			if err != nil {
				t.Fatal(err)
			}
			active, err = d.db.StartTurn(ctx, active)
			if err != nil {
				t.Fatal(err)
			}
			if action == workflow.Repair {
				peer := offlineFollowup{offlineTracking: r}
				peer.ref.Workspace = f.path
				peer.publishRepair()
			} else {
				r.revision.Verdict = "APPROVED"
				r.ci.State = "passed"
			}
			if err = d.db.ConfirmExit(ctx, active); err != nil {
				t.Fatal(err)
			}
			if name == "interrupted review" || name == "interrupted repair" {
				if _, err = d.db.EndRun(ctx, active, "", "interrupted"); err != nil {
					t.Fatal(err)
				}
			}
			if name == "late repair" {
				if _, err = d.db.EndRun(ctx, active, "", "repair_unverified"); err != nil {
					t.Fatal(err)
				}
			}
			d = reopenPoll(t, d)
			reviewPass(t, d, "Reviewing")
			saved := recoveryTask(t, d)
			if saved.RunID != active.RunID || saved.RepairRounds != active.RepairRounds || saved.CIState != r.ci.State || saved.HeadSHA != r.revision.HeadSHA {
				t.Fatal(saved)
			}
			if action == workflow.Review {
				reviewPass(t, d, "AwaitingMerge")
			} else {
				r.revision.Merged = true
				reviewPass(t, d, "Done")
				if recoveryTask(t, d).RepairRounds != 1 {
					t.Fatal("extra repair")
				}
			}
		})
	}
}

// A surviving process can still access the tree. Polling must leave it
// untouched and must not infer safe replacement after it disappears.
func TestLiveOwnerAfterRestart(t *testing.T) {
	t.Parallel()
	d, c := acceptanceFixture(t, "main")
	ctx := t.Context()
	task, _, err := d.db.Claim(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	path, err := d.tree(42).CodingPath(ctx, c.source.baseline)
	if err != nil {
		t.Fatal(err)
	}
	task, err = d.db.Begin(ctx, task, d.cfg.Coding.Agent, path, c.source.baseline, "main")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := d.start(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFetchHelper$", "--", "fetch-child")
	child.Dir = path
	input, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	child.Stdout = &output
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			_ = input.Close()
			_ = child.Wait()
		}
	}()
	d = reopenPoll(t, d)
	check := func() {
		t.Helper()
		res, err := d.run(ctx, 42, Resume{})
		if err != nil || len(res) != 1 || res[0].Reason != terminationUnconfirmed || c.starts != 1 {
			t.Fatal(res, err)
		}
	}
	check()
	if _, err = input.Write([]byte("alive")); err != nil {
		t.Fatal(err)
	}
	_ = input.Close()
	if err = child.Wait(); err != nil || output.String() != "alive" {
		t.Fatal(err)
	}
	check()
}

type emptyFeed struct{ *offlineSource }

func (emptyFeed) PollIssues(context.Context, string, []string) ([]platform.Issue, error) {
	return nil, nil
}

func TestDeadlineAfterCreation(t *testing.T) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	task, _, err := d.db.Claim(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	c.after = func(c *offlineCoder) { c.publish(); c.source.ambiguous = true }
	out := d.implement(ctx, c.source.issue, &task)
	expired, cancel := context.WithDeadline(ctx, time.Unix(1, 0))
	defer cancel()
	res, err := d.finishCoding(expired, task, out)
	if err != nil || res.Reason != "interrupted" || res.PullRequest != 0 {
		t.Fatal(res, err)
	}
	c.source.ambiguous = false
	d.source = emptyFeed{c.source}
	d.cfg.CI.Mode = "disabled"
	d.remote = &gates{r: platform.Revision{HeadSHA: c.source.pr.HeadSHA, BaseSHA: task.BaselineSHA, Verdict: "APPROVED"}}
	for _, phase := range []string{"Reviewing", "AwaitingMerge", "AwaitingMerge"} {
		d = reopenPoll(t, d)
		reviewPass(t, d, phase)
		saved := recoveryTask(t, d)
		if saved.RunID != task.RunID || saved.HeadSHA != c.source.pr.HeadSHA || c.starts != 1 || c.turns != 1 || c.writes != 1 {
			t.Fatal(saved)
		}
	}
}

// Leave the repair commit exclusively in the managed tree. The platform
// still reports the original revision, first open and then merged.
func unpushedRepair(t *testing.T, d dispatcher) (store.Task, string) {
	t.Helper()
	ctx := t.Context()
	task := recoveryTask(t, d)
	active, err := d.db.BeginRun(ctx, task, "repair", d.cfg.Coding.Agent, task.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := d.db.Session(ctx, active, "Coder")
	if err != nil {
		t.Fatal(err)
	}
	active, err = d.db.SaveSession(ctx, active, saved.ID, saved.Options)
	if err != nil {
		t.Fatal(err)
	}
	active, err = d.db.StartTurn(ctx, active)
	if err != nil {
		t.Fatal(err)
	}
	acceptanceGit(t, task.Workspace, "commit", "--allow-empty", "-m", "local repair")
	return active, acceptanceGit(t, task.Workspace, "rev-parse", "HEAD")
}

func checkRetainedRepair(t *testing.T, d dispatcher, active store.Task, local string) {
	t.Helper()
	saved := recoveryTask(t, d)
	if saved.Phase != "Done" || saved.HeadSHA != active.HeadSHA || saved.RunID != active.RunID || saved.RepairRounds != 1 || local == saved.HeadSHA || acceptanceGit(t, saved.Workspace, "rev-parse", "HEAD") != local {
		t.Fatal(saved)
	}
}

func TestMergeBeforeRepairPush(t *testing.T) {
	t.Parallel()
	d, r := reviewFixture(t)
	active, local := unpushedRepair(t, d)
	d = reopenPoll(t, d)
	reviewPass(t, d, "Blocked")
	if recoveryTask(t, d).HeadSHA != active.HeadSHA {
		t.Fatal("adopted local commit")
	}
	r.revision.Merged, r.revision.MergedByType = true, "User"
	d = reopenPoll(t, d)
	reviewPass(t, d, "Done")
	checkRetainedRepair(t, d, active, local)
}

// The linked change already exists when the ACP peer asks for human input
// or reports that the session's effective options changed.
type blockedAfterPublish struct {
	coder
	err error
}

func (p blockedAfterPublish) Prompt(ctx context.Context, text string) (agent.Turn, error) {
	if _, err := p.coder.Prompt(ctx, text); err != nil {
		return agent.Turn{}, err
	}
	return agent.Turn{}, errors.Join(p.err, errors.New("stopped ACP turn"))
}

func publishThenBlock(t *testing.T, failure error, after func()) (dispatcher, *offlineCoder) {
	t.Helper()
	d, c := acceptanceFixture(t, "main")
	c.after = func(c *offlineCoder) {
		c.publish()
		if after != nil {
			after()
		}
	}
	start := d.start
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		peer, err := start(ctx, task)
		return blockedAfterPublish{peer, failure}, err
	}
	return d, c
}

func TestPermissionBeforeFinish(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, c := publishThenBlock(t, agent.ErrPermission, nil)
	task, _, err := d.db.Claim(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	if out := d.implement(ctx, c.source.issue, &task); out.Reason != "permission" {
		t.Fatal(out)
	}
	// Simulate a crash after Close but before Finish records the block.
	d.remote = &gates{r: platform.Revision{HeadSHA: c.source.pr.HeadSHA, BaseSHA: task.BaselineSHA}}
	d = reopenPoll(t, d)
	for range 2 {
		if got := reviewPass(t, d, "Blocked"); got.Reason != terminationUnconfirmed {
			t.Fatal(got)
		}
	}
}

func TestPermissionAfterPublication(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		err    error
		cancel bool
	}{
		{"permission", agent.ErrPermission, false},
		{"options", agent.ErrOptions, false},
		{"cancelled", agent.ErrPermission, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			run, cancel := context.WithCancel(ctx)
			defer cancel()
			var after func()
			if tc.cancel {
				after = cancel
			}
			d, c := publishThenBlock(t, tc.err, after)
			initial, err := d.claim(run, &candidate{issue: c.source.issue})
			if err != nil {
				t.Fatal(err)
			}
			task := recoveryTask(t, d)
			d.remote = &gates{r: platform.Revision{HeadSHA: c.source.pr.HeadSHA, BaseSHA: task.BaselineSHA}}
			d.follow = func(context.Context, store.Task, string, string) (coder, error) {
				t.Error("launched follow-up after permission block")
				return nil, errors.New("unexpected launch")
			}
			for _, issue := range []int64{0, 42, 0} {
				d = reopenPoll(t, d)
				got, err := d.run(ctx, issue, Resume{})
				saved := recoveryTask(t, d)
				if err != nil || len(got) != 1 || got[0].Phase != "Blocked" || got[0].Reason != "permission" || initial != got[0] ||
					saved.Version != task.Version || saved.RunID != task.RunID || saved.RepairRounds != 0 || c.starts != 1 || c.turns != 1 || c.closes != 1 || c.writes != 1 {
					t.Fatal(initial, got, saved, err)
				}
			}
		})
	}
}
