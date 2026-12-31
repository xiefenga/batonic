package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

func checkSingleReview(t *testing.T, d dispatcher, r *offlineTracking) {
	t.Helper()
	starts := 0
	d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
		starts++
		if purpose != "review" || starts != 1 {
			t.Fatal("unexpected launch", purpose)
		}
		return &offlineFollowup{offlineTracking: r, run: run, ref: agent.Reference{Agent: d.cfg.Review.Agent, Role: agent.Reviewer, Workspace: path, ID: "review-A"}}, nil
	}
	if got := reviewPass(t, reopenPoll(t, d), "Reviewing"); got.Verdict != "CHANGES_REQUESTED" || starts != 1 {
		t.Fatal(got, starts)
	}
}

func TestEditsDuringPublication(t *testing.T) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	listed := c.source.issue
	c.source.issue.Title = "Updated before dispatch"
	c.source.issue.UpdatedAt = time.Now()
	start := d.start
	var guard *turnGuard
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		peer, err := start(ctx, task)
		guard = &turnGuard{d: d, run: task, coder: peer}
		return guard, err
	}
	c.after = func(c *offlineCoder) {
		c.source.issue.Body = "Additional acceptance criteria"
		if !guard.allowToken(ctx) {
			t.Fatal("edit denied a valid writer")
		}
		c.publishCommit(ctx)
		c.source.issue.Title = "Updated after publication"
	}
	out, err := d.claim(ctx, &candidate{issue: listed})
	if err != nil || out.PullRequest != 7 || c.starts != 1 || c.writes != 1 || c.turns != 1 {
		t.Fatal(out, err, c.starts, c.writes)
	}
	d, r := trackingFixture(t, d, c)
	checkSingleReview(t, d, r)
}

func TestReauthorizeChange(t *testing.T) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	task, created, err := d.claimTask(ctx, 42)
	if err != nil || !created {
		t.Fatal(err)
	}
	task.IssueDigest = legacyDigest(c.source.issue)
	task = publishedRun(ctx, t, d, c, task, publishedTree(ctx, t, d, c))
	pr := c.source.pr
	task, err = d.db.Finish(ctx, task, store.Outcome{Reason: "authorization", Branch: pr.Branch, HeadSHA: pr.HeadSHA})
	if err != nil {
		t.Fatal(err)
	}
	c.source.issue.Body = "new requirements"
	d, r := trackingFixture(t, d, c)
	s := &publicationSource{offlineSource: c.source, remote: pr.HeadSHA}
	d.source = s
	r.revision.TargetSHA = strings.Repeat("a", 40)
	key := Resume{Reauthorize: true, Run: task.RunID, Version: task.Version, Branch: pr.Branch, SHA: pr.HeadSHA}
	reject := func(k Resume) {
		t.Helper()
		if _, err := d.run(ctx, 42, k); err == nil || c.starts != 0 {
			t.Fatal("accepted unsafe recovery", k)
		}
		if now, err := d.db.Task(ctx, d.p.ID, 42); err != nil || now.Version != task.Version || now.Reason != "authorization" || now.PullRequest != 0 {
			t.Fatal(now)
		}
		if tip, err := d.db.GitHubTarget(ctx, task); err != nil || tip != task.BaselineSHA {
			t.Fatal(tip, err)
		}
	}
	bad := key
	bad.Version++
	reject(bad)
	bad = key
	bad.Reauthorize, bad.Coding = false, true
	reject(bad)
	s.pr = nil
	reject(key)
	s.pr = pr
	s.issue.Incomplete = true
	reject(key)
	s.issue.Incomplete = false
	s.revoked = true
	reject(key)
	s.revoked = false
	s.issue.Body = "Target branch: other"
	reject(key)
	s.issue.Body = "edited"
	s.remote = task.BaselineSHA
	reject(key)
	s.remote = key.SHA
	dirty := filepath.Join(task.Workspace, "dirty")
	if err := os.WriteFile(dirty, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	reject(key)
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	d = reopenPoll(t, d)
	out, err := d.run(ctx, 42, key)
	if err != nil || len(out) != 1 || out[0].PullRequest != 7 || out[0].Phase != "Reviewing" {
		t.Fatal(out, err)
	}
	if _, err = d.run(ctx, 42, key); err == nil || c.starts != 0 {
		t.Fatal("replayed recovery")
	}
	checkSingleReview(t, d, r)
}

func TestReviewIssueRefresh(t *testing.T) {
	d, r := reviewFixture(t)
	ctx := t.Context()
	task := recoveryTask(t, d)
	r.source.issue.Incomplete = true
	if ok, err := d.authority(ctx, task); ok || !platform.Retryable(err) {
		t.Fatal(ok, err)
	}
	r.source.issue.Incomplete = false
	r.source.issue.Body = "Target branch: main"
	if got := reviewPass(t, d, "Blocked"); got.Reason != "base_changed" {
		t.Fatal(got)
	}
}
