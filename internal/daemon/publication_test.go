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
	remote    string
	err       error
	targetErr error
}

func (s *publicationSource) BranchSHA(ctx context.Context, repo, branch string) (string, error) {
	if branch == "topic" {
		return s.remote, s.err
	}
	if s.targetErr != nil {
		return "", s.targetErr
	}
	return s.offlineSource.BranchSHA(ctx, repo, branch)
}

// Seed the state immediately before recovery. Each case gets a private
// worktree, database, prompted session and exit proof without repeating the
// initial fetch and coding turn. The compatible case exercises both turns.
func seedUnpublished(t *testing.T, d dispatcher, c *offlineCoder) {
	t.Helper()
	seedBoundPublication(t, d, c, issueDigest(c.source.issue))
}

func seedBoundPublication(t *testing.T, d dispatcher, c *offlineCoder, digest string) {
	t.Helper()
	ctx := t.Context()
	task, created, err := d.claimTask(ctx, 42)
	if err != nil || !created {
		t.Fatal(task, err)
	}
	task.IssueDigest = digest
	seed := fixtureSeed(t, c.source.target)
	task = publishedRun(ctx, t, d, c, task, seed.codingTree(ctx, t, d))
	if _, err = d.db.Finish(ctx, task, store.Outcome{Reason: "uncertain", Branch: "topic", HeadSHA: seed.head}); err != nil {
		t.Fatal(err)
	}
}

func TestResumeUnpublished(t *testing.T) {
	for _, mode := range []string{"legacy edit", "legacy revoke", "compatible", "after fetch retry", "conflict", "late", "during open", "delayed", "rate_limit", "retry_exhausted", "foreign push", "deleted push"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d, c := acceptanceFixture(t, "main")
			s := &publicationSource{offlineSource: c.source, err: platform.ErrBranchMissing}
			d.source = s
			switch mode {
			case "legacy edit", "legacy revoke":
				seedBoundPublication(t, d, c, legacyDigest(s.issue))
			case "after fetch retry":
				start := d.start
				d.start = transientStart(d)
				if _, err := d.run(ctx, 42, Resume{}); err != nil {
					t.Fatal(err)
				}
				retry := failedStartup(t, d.home, store.StartupFetch)
				s.baseline = advanceRemote(t, c.remote, retry.SHA)
				d.source, d.start = advancingSource{s.offlineSource, retry.SHA}, start
				c.after = func(c *offlineCoder) { c.publishCommit(ctx); c.source.pr = nil }
				if out, err := d.run(ctx, 42, retry); err != nil || len(out) != 1 || out[0].Reason != "uncertain" {
					t.Fatal(out, err)
				}
				d.source = s
			case "compatible":
				c.after = func(c *offlineCoder) { c.publishCommit(ctx); c.source.pr = nil }
				if out, err := d.claim(ctx, &candidate{issue: s.issue}); err != nil || out.Reason != "uncertain" {
					t.Fatal(out, err)
				}
			default:
				seedUnpublished(t, d, c)
			}
			initialStarts := c.starts
			if mode == "compatible" && initialStarts != 1 {
				t.Fatal("expected one initial Coder", initialStarts)
			}
			d = reopenPoll(t, d)
			task := recoveryTask(t, d)
			if mode == "after fetch retry" && (task.InitialSHA == task.BaselineSHA || task.BaselineSHA != s.baseline || task.IssueDigest != issueDigest(s.issue) || initialStarts != 1) {
				t.Fatal(task, initialStarts)
			}
			path := task.Workspace
			r := Resume{Coding: true, Run: task.RunID, Version: task.Version, Branch: task.Branch, SHA: task.HeadSHA}
			reject := func(bad Resume) {
				t.Helper()
				if _, err := d.run(ctx, 42, bad); err == nil || c.starts != initialStarts {
					t.Fatal("unsafe continuation", bad, err)
				}
			}
			// These checks all precede the mode-specific platform effects.
			if mode == "compatible" {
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
				s.err = platform.ErrBranchMissing
				s.ambiguous = true
				reject(r)
				s.ambiguous = false
			}
			if mode == "late" {
				s.err = nil
				s.remote = task.HeadSHA
				reject(r)
				s.remote = task.BaselineSHA
				reject(r)
				s.remote = ""
				s.err = platform.ErrBranchMissing
				reject(r)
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
			lateReason := map[string]string{"delayed": "ambiguous", "rate_limit": "rate_limit", "retry_exhausted": "retry_exhausted"}[mode]
			var guard *turnGuard
			d.start = func(ctx context.Context, active store.Task) (coder, error) {
				if mode == "delayed" {
					s.remote, s.err = r.SHA, nil
				}
				if mode == "rate_limit" {
					s.targetErr = platform.ErrRateLimit
				}
				if mode == "retry_exhausted" {
					s.targetErr = platform.ErrTransient
				}
				if mode == "during open" {
					// Dependency screening belongs to the original first prompt.
					// A newly visible PR still needs observation after this edit.
					s.issue.Body = "new criteria and a blocker"
					s.issue.BlockedBy = 1
				}
				if mode == "during open" || s.targetErr != nil {
					s.remote, s.err = r.SHA, nil
					s.pr = &platform.PullRequest{Number: 7, Branch: r.Branch, Target: "main", HeadSHA: r.SHA}
				}
				c.starts++
				c.task = active
				_, err := d.workspaceEnv(ctx, active, "implement", path, nil, nil)
				guard = &turnGuard{d: d, run: active, coder: resumedCoder{c}}
				return guard, err
			}
			c.after = func(c *offlineCoder) {
				if strings.HasPrefix(mode, "legacy ") {
					saved, e := d.db.Task(ctx, d.p.ID, 42)
					if e != nil || saved.IssueDigest != issueDigest(s.issue) {
						t.Fatal("legacy writer not upgraded", saved, e)
					}
					s.issue.Body = "edited during resume"
					s.revoked = mode == "legacy revoke"
				}
				if mode == "late" || mode == "during open" || lateReason != "" {
					t.Fatal("replayed a late write")
				}
				if mode == "foreign push" || mode == "deleted push" {
					if !guard.allowToken(ctx) {
						t.Fatal("initial credential denied")
					}
					s.remote, s.err = r.SHA, nil
					if mode == "foreign push" {
						s.remote = task.BaselineSHA
					}
					if guard.allowToken(ctx) != (mode == "deleted push") {
						t.Fatal("incorrect live branch decision")
					}
					s.remote, s.err = "", platform.ErrBranchMissing
					if guard.allowToken(ctx) {
						t.Fatal("deleted branch allowed a second push")
					}
					s.remote, s.err = r.SHA, nil
					if guard.allowToken(ctx) {
						t.Fatal("restored branch erased a stop")
					}
					s.remote, s.err = "", platform.ErrBranchMissing
					return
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
			if mode == "legacy revoke" {
				if err != nil || len(out) != 1 || out[0].Reason != "authorization" {
					t.Fatal(out, err)
				}
				s.revoked = false
				s.remote, s.err = r.SHA, nil
				saved := recoveryTask(t, d)
				key := Resume{Reauthorize: true, Run: saved.RunID, Version: saved.Version, SHA: r.SHA, Branch: r.Branch}
				if _, e := d.run(ctx, 42, key); !errors.Is(e, store.ErrStale) {
					t.Fatal("reopened revoked writer", e)
				}
				return
			}
			if lateReason != "" {
				s.targetErr = nil
				if err != nil || len(out) != 1 || out[0].Reason != lateReason {
					t.Fatal(out, err)
				}
				d = reopenPoll(t, d)
				tracked, e := d.db.ListPoll(ctx, d.p.ID)
				if e != nil || len(tracked) != 1 || tracked[0].Turns != 0 {
					t.Fatal("lost blocked continuation", tracked, e)
				}
				again := r
				again.Run, again.Version = tracked[0].RunID, tracked[0].Version
				if _, e = d.run(ctx, 42, again); !errors.Is(e, store.ErrStale) {
					t.Fatal("allowed new prompt", e)
				}
				s.pr = &platform.PullRequest{Number: 7, Branch: r.Branch, Target: "main", HeadSHA: r.SHA}
				s.remote = task.BaselineSHA
				if check, e := d.run(ctx, 42, Resume{}); e != nil || len(check) != 1 || check[0].Phase != "Blocked" {
					t.Fatal("accepted foreign head", check, e)
				}
				s.remote = r.SHA
				out, err = d.run(ctx, 42, Resume{})
			}
			if mode == "foreign push" || mode == "deleted push" {
				if err != nil || len(out) != 1 || out[0].Phase != "Blocked" {
					t.Fatal(out, err)
				}
				d = reopenPoll(t, d)
				blocked := recoveryTask(t, d)
				r.Run, r.Version = blocked.RunID, blocked.Version
				if _, err = d.run(ctx, 42, r); !errors.Is(err, store.ErrStale) || c.starts != initialStarts+1 {
					t.Fatal("replayed after restart", err)
				}
				return
			}
			if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || out[0].Rounds != 0 {
				t.Fatal(out, err)
			}
			saved := recoveryTask(t, d)
			if mode == "late" && c.starts != initialStarts {
				t.Fatal("started Coder for existing PR")
			}
			if (mode == "during open" || lateReason != "") && (saved.Turns != 0 || saved.RunID == task.RunID || c.starts != initialStarts+1) {
				t.Fatal(saved)
			}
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

type rejectedAdvance struct {
	tracking
	err error
}

func (r rejectedAdvance) VerifyTarget(context.Context, string, string, string, string, string) error {
	return r.err
}

func TestInitialFetchVerificationFailure(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{platform.ErrRateLimit, "rate_limit"}, {platform.ErrTargetChanged, "base_changed"}, {platform.ErrTriggerRevoked, "authorization"}, {platform.ErrTransient, "retry_exhausted"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()
			d, c := acceptanceFixture(t, "main")
			d.remote = rejectedAdvance{err: tc.err}
			d.start = func(ctx context.Context, task store.Task) (coder, error) {
				fixtureGit(ctx, t, c.remote, "commit", "--allow-empty", "-m", "advance main")
				c.source.baseline = fixtureGit(ctx, t, c.remote, "rev-parse", "HEAD")
				if errors.Is(tc.err, platform.ErrTriggerRevoked) {
					c.source.revoked = true
				}
				_, err := d.workspaceEnv(ctx, task, "implement", task.Workspace, nil, func(dir, ref string) error {
					return c.fetchCommand(ctx, dir, task.Target, ref).Run()
				})
				if !errors.Is(err, tc.err) {
					t.Fatal("lost verification error", err)
				}
				return nil, err
			}
			out, err := d.claim(t.Context(), &candidate{issue: c.source.issue})
			if err != nil || out.Reason != tc.want || c.turns != 0 {
				t.Fatal(out, err)
			}
		})
	}
}

func TestInterruptedPublicationBinding(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	s := &publicationSource{offlineSource: c.source, err: platform.ErrBranchMissing}
	d.source = s
	seedUnpublished(t, d, c)
	task := recoveryTask(t, d)
	r := Resume{Coding: true, Run: task.RunID, Version: task.Version, Branch: task.Branch, SHA: task.HeadSHA}
	d.start = func(_ context.Context, active store.Task) (coder, error) {
		c.starts++
		c.task = active
		return resumedCoder{c}, nil
	}
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	c.after = func(*offlineCoder) { cancel() }
	_, _ = d.resumePublication(interrupted, task, r)
	d = reopenPoll(t, d)
	stopped := recoveryTask(t, d)
	if stopped.Reason != "interrupted" || stopped.Turns != 1 || stopped.Branch != r.Branch || stopped.HeadSHA != r.SHA {
		t.Fatal(stopped)
	}
	if out, err := d.run(ctx, 42, Resume{}); err != nil || len(out) != 1 || out[0].Reason != "interrupted" {
		t.Fatal(out, err)
	}
	stopped = recoveryTask(t, d)
	r.Run, r.Version = stopped.RunID, stopped.Version
	path := stopped.Workspace
	git := func(args ...string) string { return fixtureGit(ctx, t, path, args...) }
	reject := func() {
		t.Helper()
		bad := r
		bad.Branch, bad.SHA = git("branch", "--show-current"), git("rev-parse", "HEAD")
		if _, err := d.run(ctx, 42, bad); !errors.Is(err, store.ErrStale) || c.starts != 1 {
			t.Fatal(bad, err)
		}
	}
	git("switch", "-c", "other")
	reject()
	git("branch", "-m", "topic", "saved")
	git("switch", "-c", "topic", stopped.BaselineSHA)
	git("commit", "--allow-empty", "-m", "replacement")
	reject()
	git("branch", "-m", "replacement")
	git("switch", "saved")
	git("branch", "-m", "topic")
	git("commit", "--allow-empty", "-m", "integrated")
	r.SHA = git("rev-parse", "HEAD")
	c.after = func(*offlineCoder) {
		s.pr = &platform.PullRequest{Number: 7, Branch: r.Branch, Target: "main", HeadSHA: r.SHA}
	}
	if out, err := d.run(ctx, 42, r); err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || c.starts != 2 {
		t.Fatal(out, err)
	}
}

func TestInterruptedMergeAfterTransientRead(t *testing.T) {
	for reason, failure := range map[string]error{"rate_limit": platform.ErrRateLimit, "retry_exhausted": platform.ErrTransient} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d, c := acceptanceFixture(t, "main")
			s := &publicationSource{offlineSource: c.source, err: platform.ErrBranchMissing}
			d.source = s
			seedUnpublished(t, d, c)
			task := recoveryTask(t, d)
			git := func(args ...string) string { return fixtureGit(ctx, t, task.Workspace, args...) }
			write := func(text string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(task.Workspace, "change.txt"), []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
			}
			git("switch", "-c", "upstream", task.BaselineSHA)
			write("upstream\n")
			git("add", "change.txt")
			git("commit", "-m", "upstream")
			s.baseline = git("rev-parse", "HEAD")
			git("switch", task.Branch)
			g := &offlineTracking{offlineCoder: c}
			d.remote = advancingTarget{tracking: g, next: map[string]string{task.BaselineSHA: s.baseline, s.baseline: s.baseline}}
			d.start = func(_ context.Context, active store.Task) (coder, error) {
				c.starts++
				c.task = active
				return resumedCoder{c}, nil
			}
			interrupted, cancel := context.WithCancel(ctx)
			defer cancel()
			c.after = func(*offlineCoder) {
				if err := fixtureGitCommand(ctx, task.Workspace, "merge", s.baseline).Run(); err == nil {
					t.Fatal("expected conflict")
				}
				write("both\n")
				git("commit", "-am", "resolve")
				cancel()
			}
			r := Resume{Coding: true, Run: task.RunID, Version: task.Version, Branch: task.Branch, SHA: task.HeadSHA}
			if out, err := d.resumePublication(interrupted, task, r); err != nil || out.Reason != "interrupted" {
				t.Fatal(out, err)
			}
			stopped := recoveryTask(t, d)
			head := git("rev-parse", "HEAD")
			if stopped.HeadSHA != task.HeadSHA || head == task.HeadSHA {
				t.Fatal(stopped, head)
			}
			s.targetErr = failure
			if out, err := d.run(ctx, 42, Resume{}); err != nil || len(out) != 1 || out[0].Reason != reason || out[0].PullRequest != 0 {
				t.Fatal(out, err)
			}
			d = reopenPoll(t, d)
			blocked := recoveryTask(t, d)
			if blocked.HeadSHA != head || blocked.Branch != task.Branch || blocked.Reason != reason {
				t.Fatal(blocked)
			}
			s.targetErr = nil
			r.Run, r.Version, r.SHA = blocked.RunID, blocked.Version, head
			if _, err := d.run(ctx, 42, r); !errors.Is(err, store.ErrStale) || c.starts != 1 {
				t.Fatal("allowed repeat publication", err)
			}
			s.remote, s.err = head, nil
			s.pr = &platform.PullRequest{Number: 7, Branch: task.Branch, Target: "main", HeadSHA: head}
			g.revision = platform.Revision{HeadSHA: head, BaseSHA: task.BaselineSHA, TargetSHA: s.baseline, IssueState: "OPEN"}
			g.ci = platform.CI{HeadSHA: head, State: "pending"}
			if out, err := d.run(ctx, 42, Resume{}); err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || out[0].PullRequest != 7 {
				t.Fatal(out, err)
			}
			saved := recoveryTask(t, d)
			if saved.HeadSHA != head || saved.Branch != task.Branch || saved.BaselineSHA != task.BaselineSHA || saved.RunID != stopped.RunID || saved.RepairRounds != 0 || c.starts != 1 {
				t.Fatal(saved)
			}
		})
	}
}

func TestOrphanInitialWrite(t *testing.T) {
	t.Run("probe", func(t *testing.T) { orphanInitialWrite(t, false) })
	t.Run("certified", func(t *testing.T) { orphanInitialWrite(t, true) })
}

func orphanInitialWrite(t *testing.T, certified bool) {
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	seed := fixtureSeed(t, c.source.target)
	task, created, err := d.claimTask(ctx, 42)
	if err != nil || !created {
		t.Fatal(task, err)
	}
	task.IssueDigest = issueDigest(c.source.issue)
	ok := func(task store.Task, err error) store.Task {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	task = ok(d.db.Begin(ctx, task, d.cfg.Coding.Agent, seed.codingTree(ctx, t, d), seed.base, c.source.target))
	if err := d.db.RecordTree(ctx, task, "initial"); err != nil {
		t.Fatal(err)
	}
	task = ok(d.db.SaveSession(ctx, task, "session-A", nil))
	task = ok(d.db.StartTurn(ctx, task))
	guard := turnGuard{d: d, run: task}
	guard.turn.Store(&task)
	if !guard.allowToken(ctx) {
		t.Fatal("initial credentials denied")
	}
	if certified {
		if err := d.db.ConfirmExit(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	d = reopenPoll(t, d)
	if err := d.db.RecoverOwners(ctx, func(key string) bool {
		if certified {
			t.Fatal("probed certified writer")
		}
		return key == "initial"
	}); err != nil {
		t.Fatal(err)
	}
	task = recoveryTask(t, d)
	if task.Reason != "uncertain" {
		t.Fatal(task)
	}
	d.source = &publicationSource{offlineSource: c.source, err: platform.ErrBranchMissing}
	req := Resume{Run: task.RunID, Version: task.Version, Branch: "topic", SHA: seed.head}
	d.start = func(context.Context, store.Task) (coder, error) { t.Fatal("replayed push"); return nil, nil }
	if _, err := d.resumePublication(ctx, task, req); !errors.Is(err, store.ErrStale) {
		t.Fatal(err)
	}
	c.source.pr = &platform.PullRequest{Number: 7, Branch: "topic", Target: c.source.target, HeadSHA: seed.head}
	d.source = &publicationSource{offlineSource: c.source, remote: seed.head}
	if res, err := d.resumePublication(ctx, task, req); err != nil || res.Phase != "Reviewing" {
		t.Fatal(res, err)
	}
}
