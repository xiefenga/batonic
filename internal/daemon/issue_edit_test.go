package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/store"
)

func legacyBlock(ctx context.Context, t *testing.T, d dispatcher, c *offlineCoder) store.Task {
	t.Helper()
	task, created, err := d.claimTask(ctx, 42, 0)
	if err != nil || !created {
		t.Fatal(err)
	}
	task = publishedRun(ctx, t, d, c, task, publishedTree(ctx, t, d, c))
	task, err = d.db.Finish(ctx, task, blocked("authorization"))
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func legacyRequest(task store.Task) Resume {
	return Resume{Run: task.RunID, Version: task.Version, SHA: task.BaselineSHA, Reauthorize: true}
}

func TestLegacyAuthorization(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	task := legacyBlock(ctx, t, d, c)
	d, g := trackingFixture(t, d, c)
	d = reopenPoll(t, d)
	req := legacyRequest(task)
	status, err := store.ReadStatus(ctx, d.home, false, 42)
	if err != nil || len(status) != 1 || !status[0].Reauthorize {
		t.Fatal(status, err)
	}
	if _, err = d.run(ctx, 42, Resume{}); err != nil || recoveryTask(t, d).Version != task.Version {
		t.Fatal("automatic recovery", err)
	}
	reject := func(r Resume) {
		t.Helper()
		_, err := d.run(ctx, 42, r)
		saved, readErr := d.db.Task(ctx, d.p.ID, 42)
		if err == nil || readErr != nil || saved.Version != task.Version {
			t.Fatal("accepted stale evidence", err)
		}
	}
	stale := req
	stale.Version++
	reject(stale)
	c.source.revoked = true
	reject(req)
	c.source.revoked = false
	c.source.issue.Body = "Target branch: other"
	reject(req)
	c.source.issue.Body = "revised acceptance criteria"
	c.source.ambiguous = true
	reject(req)
	c.source.ambiguous = false
	g.revision.HeadSHA = task.BaselineSHA
	reject(req)
	g.revision.HeadSHA = c.source.pr.HeadSHA
	g.revision.TargetSHA = strings.Repeat("b", 40)
	reject(req)
	g.revision.TargetSHA = strings.Repeat("a", 40)
	file := filepath.Join(task.Workspace, "untracked")
	if err = os.WriteFile(file, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	reject(req)
	if err = os.Remove(file); err != nil {
		t.Fatal(err)
	}
	res, err := d.run(ctx, 42, req)
	if err != nil || len(res) != 1 || res[0].Phase != "Reviewing" || res[0].PullRequest != 7 {
		t.Fatal(res, err)
	}
	task = recoveryTask(t, d)
	reject(req)
	history, err := store.ReadHistory(ctx, d.home, 42, 10)
	if err != nil || len(history) != 1 || history[0].Reason != "authorization" || history[0].ID != req.Run || task.RepairRounds != 0 {
		t.Fatal(history, err)
	}
	verifyFirstReview(t, d, g)
}

func verifyFirstReview(t *testing.T, d dispatcher, g *offlineTracking) {
	t.Helper()
	reviews := 0
	d.follow = func(ctx context.Context, run store.Task, purpose, path string) (coder, error) {
		reviews++
		if purpose != "review" {
			t.Fatal(purpose)
		}
		return &offlineFollowup{offlineTracking: g, run: run, ref: agent.Reference{Agent: run.Agent, Role: agent.Reviewer, Workspace: path, ID: "reviewer"}}, nil
	}
	reviewPass(t, reopenPoll(t, d), "Reviewing")
	if reviews != 1 || g.revision.Verdict != "CHANGES_REQUESTED" {
		t.Fatal(reviews, g.revision)
	}
}

func TestRequirementsEdits(t *testing.T) {
	t.Parallel()
	d, c := acceptanceFixture(t, "main")
	queued := c.source.issue
	c.source.issue.Title = "Changed before dispatch"
	c.source.issue.UpdatedAt = time.Now()
	c.after = func(c *offlineCoder) {
		c.publish()
		c.source.issue.Body = "Additional acceptance criteria"
		c.source.issue.UpdatedAt = time.Now()
	}
	res, err := d.claim(t.Context(), &candidate{issue: queued})
	if err != nil || res.PullRequest != 7 || c.starts != 1 || c.turns != 1 || c.writes != 1 {
		t.Fatal(res, err)
	}
	d, g := trackingFixture(t, d, c)
	verifyFirstReview(t, d, g)
}

func TestIssueChangesAfterPush(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, reason string }{
		{"metadata", ""}, {"target", "base_changed"}, {"identity", "issue_changed"}, {"incomplete", "ambiguous"}, {"revoked", "authorization"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, c := acceptanceFixture(t, "main")
			original := c.source.issue
			c.after = func(c *offlineCoder) {
				c.publish()
				switch tc.name {
				case "metadata":
					c.source.issue.UpdatedAt = time.Now()
				case "target":
					c.source.issue.Body = "Target branch: release"
				case "identity":
					c.source.issue.ID++
				case "incomplete":
					c.source.issue.Incomplete = true
				case "revoked":
					c.source.revoked = true
				}
			}
			ctx := t.Context()
			out, err := d.run(ctx, 42, Resume{})
			if err != nil || len(out) != 1 || out[0].Reason != tc.reason {
				t.Fatal(out, err)
			}
			c.source.issue, c.source.revoked = original, false
			d, _ = trackingFixture(t, d, c)
			task := recoveryTask(t, d)
			switch tc.name {
			case "metadata":
				if task.PullRequest != 7 {
					t.Fatal(task)
				}
			case "incomplete":
				reviewPass(t, reopenPoll(t, d), "Reviewing")
			default:
				if _, err = d.run(ctx, 42, legacyRequest(task)); err == nil {
					t.Fatal("reauthorized new run")
				}
				if _, err = d.run(ctx, 42, Resume{}); err != nil || recoveryTask(t, d).Reason != tc.reason {
					t.Fatal(err)
				}
			}
			if c.starts != 1 || c.writes != 1 || c.turns != 1 {
				t.Fatal("repeated implementation")
			}
		})
	}
}

func TestLegacyControls(t *testing.T) {
	t.Parallel()
	for _, cancel := range []bool{false, true} {
		d, c := acceptanceFixture(t, "main")
		ctx := t.Context()
		task := legacyBlock(ctx, t, d, c)
		stopped, err := d.db.SetControls(ctx, task, !cancel, cancel)
		if err != nil {
			t.Fatal(err)
		}
		for _, request := range []Resume{legacyRequest(task), legacyRequest(stopped)} {
			if _, err = d.run(ctx, 42, request); err == nil {
				t.Fatal("ignored control")
			}
		}
		if saved := recoveryTask(t, d); saved.Version != stopped.Version || saved.PullRequest != 0 {
			t.Fatal(saved)
		}
	}
}
