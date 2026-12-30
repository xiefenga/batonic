package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

type advancingTarget struct {
	tracking
	next map[string]string
}

func (a advancingTarget) VerifyTarget(_ context.Context, _, baseline, previous, recorded, tip string) error {
	if recorded != baseline || a.next[previous] != tip {
		return platform.ErrTargetChanged
	}
	return nil
}

func TestInitialTargetAdvances(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		d, c := acceptanceFixture(t, "main")
		ctx := t.Context()
		base, first, second := c.source.baseline, strings.Repeat("a", 40), strings.Repeat("b", 40)
		d.remote = advancingTarget{next: map[string]string{base: first, first: second}}
		var guard *turnGuard
		start := d.start
		d.start = func(ctx context.Context, task store.Task) (coder, error) {
			peer, err := start(ctx, task)
			guard = &turnGuard{d: d, run: task, coder: peer}
			return guard, err
		}
		c.after = func(c *offlineCoder) {
			c.publishCommit(ctx)
			for _, tip := range []string{first, second, second} {
				c.source.baseline = tip
				if !guard.allowToken(ctx) {
					t.Fatal("denied advance", tip)
				}
			}
			if rollback {
				c.source.baseline = first
				if guard.allowToken(ctx) {
					t.Fatal("allowed rollback")
				}
			}
		}
		out, err := d.claim(ctx, &candidate{issue: c.source.issue})
		if err != nil || rollback && out.Reason != "base_changed" || !rollback && out.Phase != "Reviewing" {
			t.Fatal(out, err)
		}
		d = reopenPoll(t, d)
		task := recoveryTask(t, d)
		if tip, err := d.db.GitHubTarget(ctx, task); err != nil || tip != second || task.BaselineSHA != base {
			t.Fatal(tip, err)
		}
		c.source.baseline = base
		if d.current(ctx, c.source.issue, task) {
			t.Fatal("accepted rollback after restart")
		}
	}
}

type publicationSource struct {
	*offlineSource
	remote string
	err    error
}

func (s *publicationSource) BranchSHA(ctx context.Context, repo, branch string) (string, error) {
	if branch == "topic" {
		return s.remote, s.err
	}
	return s.offlineSource.BranchSHA(ctx, repo, branch)
}

func TestResumeUnpublished(t *testing.T) {
	for _, mode := range []string{"compatible", "conflict", "late"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d, c := acceptanceFixture(t, "main")
			s := &publicationSource{offlineSource: c.source, err: platform.ErrBranchMissing}
			d.source = s
			c.after = func(c *offlineCoder) { c.publishCommit(ctx); c.source.pr = nil }
			if out, err := d.claim(ctx, &candidate{issue: s.issue}); err != nil || out.Reason != "uncertain" {
				t.Fatal(out, err)
			}
			d = reopenPoll(t, d)
			task := recoveryTask(t, d)
			path := task.Workspace
			r := Resume{Coding: true, Run: task.RunID, Version: task.Version, Branch: task.Branch, SHA: task.HeadSHA}
			reject := func(bad Resume) {
				t.Helper()
				if _, err := d.run(ctx, 42, bad); err == nil || c.starts != 1 {
					t.Fatal("unsafe continuation", bad, err)
				}
			}
			bad := r
			bad.Version++
			reject(bad)
			bad = r
			bad.Branch = "other"
			reject(bad)
			bad = r
			bad.SHA = task.BaselineSHA
			reject(bad)
			s.revoked = true
			reject(r)
			s.revoked = false
			s.issue.ID++
			reject(r)
			s.issue.ID--
			s.err = platform.ErrTransient
			reject(r)
			if mode == "late" {
				s.err = nil
				s.remote = task.HeadSHA
				reject(r)
				s.remote = task.BaselineSHA
				reject(r)
				s.remote = ""
				s.err = platform.ErrBranchMissing
				reject(r)
			}
			s.err = platform.ErrBranchMissing
			s.ambiguous = true
			reject(r)
			s.ambiguous = false
			if mode == "late" {
				s.pr = &platform.PullRequest{Number: 7, Branch: r.Branch, Target: "main", HeadSHA: r.SHA}
				s.remote, s.err = r.SHA, nil
			}
			if mode == "conflict" {
				fixtureGit(ctx, t, path, "switch", "-c", "upstream", task.BaselineSHA)
				if err := os.WriteFile(filepath.Join(path, "change.txt"), []byte("upstream\n"), 0600); err != nil {
					t.Fatal(err)
				}
				fixtureGit(ctx, t, path, "add", "change.txt")
				fixtureGit(ctx, t, path, "commit", "-m", "upstream")
				s.baseline = fixtureGit(ctx, t, path, "rev-parse", "HEAD")
				fixtureGit(ctx, t, path, "switch", "topic")
				d.remote = advancingTarget{next: map[string]string{task.BaselineSHA: s.baseline}}
			}
			d.start = func(ctx context.Context, active store.Task) (coder, error) {
				c.starts++
				c.task = active
				_, err := d.workspaceEnv(ctx, active, "implement", path, nil, nil)
				return resumedCoder{c}, err
			}
			c.after = func(c *offlineCoder) {
				if mode == "late" {
					t.Fatal("replayed a late write")
				}
				if mode == "conflict" {
					if err := fixtureGitCommand(ctx, path, "merge", s.baseline).Run(); err == nil {
						t.Fatal("expected conflict")
					}
					if err := os.WriteFile(filepath.Join(path, "change.txt"), []byte("both\n"), 0600); err != nil {
						t.Fatal(err)
					}
					fixtureGit(ctx, t, path, "commit", "-am", "resolve")
				}
				s.pr = &platform.PullRequest{Number: 7, Branch: r.Branch, Target: "main", HeadSHA: fixtureGit(ctx, t, path, "rev-parse", "HEAD")}
			}
			out, err := d.run(ctx, 42, r)
			if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || out[0].Rounds != 0 {
				t.Fatal(out, err)
			}
			saved := recoveryTask(t, d)
			if saved.HeadSHA != s.pr.HeadSHA || saved.BaselineSHA != task.BaselineSHA || mode != "conflict" && saved.HeadSHA != task.HeadSHA {
				t.Fatal(saved)
			}
			if _, err = d.run(ctx, 42, r); !errors.Is(err, store.ErrStale) {
				t.Fatal("replayed", err)
			}
		})
	}
}

func TestPublicationFailureReasons(t *testing.T) {
	for _, tc := range []struct {
		err    error
		reason string
	}{
		{platform.ErrTransient, "retry_exhausted"}, {platform.ErrRateLimit, "rate_limit"},
		{platform.ErrTargetChanged, "base_changed"}, {platform.ErrTriggerRevoked, "authorization"},
		{platform.ErrBranchMissing, "base_changed"}, {platform.ErrPermission, "permission"},
		{store.ErrStale, "uncertain"},
	} {
		if got := codingFailure(tc.err); got != tc.reason {
			t.Errorf("%v: got %s, want %s", tc.err, got, tc.reason)
		}
	}
}

func TestAdvanceDuringInitialFetch(t *testing.T) {
	t.Parallel()
	d, c := acceptanceFixture(t, "main")
	ctx := t.Context()
	base := c.source.baseline
	next := map[string]string{}
	d.remote = advancingTarget{next: next}
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		c.task = task
		fixtureGit(ctx, t, c.remote, "commit", "--allow-empty", "-m", "advance main")
		tip := fixtureGit(ctx, t, c.remote, "rev-parse", "HEAD")
		next[base] = tip
		c.source.baseline = tip
		_, err := d.workspaceEnv(ctx, task, "implement", task.Workspace, nil, func(dir, ref string) error {
			return c.fetchCommand(ctx, dir, task.Target, ref).Run()
		})
		if err != nil {
			return nil, err
		}
		if got := fixtureGit(ctx, t, task.Workspace, "rev-parse", "HEAD"); got != base {
			t.Fatal("baseline replaced", got)
		}
		if got, err := d.db.GitHubTarget(ctx, task); err != nil || got != tip {
			t.Fatal("unverified fetch", got, err)
		}
		return c, nil
	}
	c.after = func(c *offlineCoder) { c.publishCommit(ctx) }
	out, err := d.claim(ctx, &candidate{issue: c.source.issue})
	if err != nil || out.Phase != "Reviewing" {
		t.Fatal(out, err)
	}
}
