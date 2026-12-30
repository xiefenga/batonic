package daemon

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
)

// Only the platform and ACP peer are simulated. Polling uses a real SQLite
// registration, prompt renderer, managed Git worktree and workflow decisions.
type offlineSource struct {
	issue              github.Issue
	baseline, target   string
	revoked, ambiguous bool
	pr                 *github.PullRequest
}

func (*offlineSource) Blockers(context.Context, string, int64) ([]platform.Dependency, error) {
	return nil, nil
}
func (*offlineSource) ClosingChanges(context.Context, string, platform.Dependency) ([]platform.ClosingChange, error) {
	return nil, nil
}

func (s *offlineSource) DefaultBranch(context.Context, string) (string, error) { return "main", nil }

func (s *offlineSource) BranchSHA(_ context.Context, _, target string) (string, error) {
	if target != s.target {
		return "", errors.New("unexpected target")
	}
	return s.baseline, nil
}

func (s *offlineSource) PollIssues(context.Context, string, []string) ([]github.Issue, error) {
	// Repeat the original snapshot even after revocation to exercise rechecks.
	return []github.Issue{s.issue}, nil
}

func (s *offlineSource) RecheckIssue(context.Context, string, int64, []string) (github.Issue, error) {
	i := s.issue
	i.Eligible = !s.revoked
	return i, nil
}

func (s *offlineSource) DiscoverPullRequest(_ context.Context, _ string, issue int64, target, branch, sha string) (*github.PullRequest, error) {
	if s.ambiguous || issue != s.issue.Number || target != s.target || s.pr != nil && (s.pr.Branch != branch || s.pr.HeadSHA != sha) {
		return nil, github.ErrPullRequestUncertain
	}
	return s.pr, nil
}

func (s *offlineSource) RecoverPullRequest(ctx context.Context, repo string, issue int64, target, branch, sha string) (*github.PullRequest, error) {
	return s.DiscoverPullRequest(ctx, repo, issue, target, branch, sha)
}

type offlineCoder struct {
	t                             *testing.T
	source                        *offlineSource
	remote                        string
	observer                      *store.Store
	task                          store.Task
	starts, closes, turns, writes int
	after                         func(*offlineCoder)
}

func (c *offlineCoder) Open(ctx context.Context, prior *agent.Reference, save func(context.Context, agent.Reference) error) (agent.Reference, error) {
	if prior != nil {
		c.t.Fatal("expected a new implementation session")
	}
	ref := agent.Reference{Agent: c.task.Agent, Role: agent.Coder, Workspace: c.task.Workspace, ID: "session-A", Options: map[string]string{"mode": "native"}}
	return ref, save(ctx, ref)
}

func (c *offlineCoder) Prompt(ctx context.Context, text string) (agent.Turn, error) {
	c.turns++
	// An independent connection must already see the session and prompt
	// reservation when ACP receives the request, including continuations.
	stored, err := c.observer.Task(ctx, c.task.ProjectID, c.task.Issue)
	if err != nil || stored.RunID != c.task.RunID || stored.Workspace != c.task.Workspace ||
		stored.Phase != "Coding" || stored.Turns != c.turns || stored.SessionID != "session-A" || stored.Options["mode"] != "native" {
		c.t.Fatalf("prompt %d preceded durable session or turn: %+v %v", c.turns, stored, err)
	}
	if !strings.Contains(text, c.source.target) || !strings.Contains(text, "Closes #42") || strings.Contains(text, "Continue the same task") != (c.turns > 1) {
		c.t.Fatal("wrong issue, target or continuation prompt")
	}
	if c.after != nil {
		c.after(c)
	}
	return agent.Turn{StopReason: "end_turn"}, nil
}

func (c *offlineCoder) Close() error { c.closes++; return nil }

func (c *offlineCoder) publish() {
	c.publishCommit(c.t.Context())
}

func (c *offlineCoder) publishCommit(ctx context.Context) {
	c.writes++
	path := c.task.Workspace
	fixtureGit(ctx, c.t, path, "checkout", "-b", "topic")
	if err := os.WriteFile(filepath.Join(path, "change.txt"), []byte("implemented\n"), 0o600); err != nil {
		c.t.Fatal(err)
	}
	fixtureGit(ctx, c.t, path, "add", "change.txt")
	fixtureGit(ctx, c.t, path, "commit", "-m", "implement issue")
	c.source.pr = &github.PullRequest{Number: 7, Branch: "topic", Target: c.source.target, HeadSHA: fixtureGit(ctx, c.t, path, "rev-parse", "HEAD")}
}

func acceptanceGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return fixtureGit(t.Context(), t, dir, args...)
}

// Match production fetch options and keep both ends private to this case.
func (c *offlineCoder) fetchCommand(ctx context.Context, dir, target, ref string) *exec.Cmd {
	return fixtureGitCommand(ctx, dir, "fetch", "--no-auto-maintenance", "--no-recurse-submodules", "--no-tags", "--no-write-fetch-head", c.remote, "refs/heads/"+target+":"+ref)
}

func fixtureGitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "user.name=Fixture", "-c", "user.email=test@example.org", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = dir
	// Preserve the managed Git wrapper environment, but isolate the fixture
	// from inherited repository, index and attribution settings.
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ALLOW_PROTOCOL=file")
	return cmd
}

func fixtureGit(ctx context.Context, t *testing.T, dir string, args ...string) string {
	t.Helper()
	output, err := fixtureGitCommand(ctx, dir, args...).Output()
	if err != nil {
		t.Fatalf("git %s: %v", args[0], err)
	}
	return strings.TrimSpace(string(output))
}

// Serve fetches from a separate repository with its own history. The
// registered checkout must never run upload-pack or supply the baseline.
func offlineRemote(t *testing.T, target string) (remote, baseline string) {
	t.Helper()
	remote = t.TempDir()
	acceptanceGit(t, remote, "init", "--template=", "-b", "main")
	acceptanceGit(t, remote, "commit", "--allow-empty", "-m", "remote baseline")
	if target != "main" {
		acceptanceGit(t, remote, "checkout", "-b", target)
		acceptanceGit(t, remote, "commit", "--allow-empty", "-m", "release baseline")
	}
	return remote, acceptanceGit(t, remote, "rev-parse", target)
}

func offlineProject(t *testing.T) dispatcher {
	t.Helper()
	ctx := t.Context()
	home, repo := t.TempDir(), t.TempDir()
	db := openOfflineStore(t, home)
	p := store.Project{Path: repo, Host: "github.com", Repository: "org/project", RepositoryID: 1, OwnerID: 2, OwnerLogin: "owner", AuthorName: "Fixture", AuthorEmail: "test@example.org",
		Coder:    store.App{AppID: 3, BotID: 4, InstallationID: 5, Slug: "coder", BotLogin: "coder[bot]", KeyRef: "github.com/2/3/Coder"},
		Reviewer: store.App{AppID: 6, BotID: 23, InstallationID: 8, Slug: "reviewer", BotLogin: "reviewer[bot]", KeyRef: "github.com/2/6/Reviewer"},
	}
	var err error
	p.ID, err = db.Register(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(home, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Execution.MaxTurns = 2
	return dispatcher{db: db, p: githubProject(p), home: home, cfg: cfg}
}

func openOfflineStore(t *testing.T, home string) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func acceptanceFixture(t *testing.T, target string) (dispatcher, *offlineCoder) {
	t.Helper()
	return projectFixture(t, offlineProject(t), target)
}

func projectFixture(t *testing.T, d dispatcher, target string) (dispatcher, *offlineCoder) {
	t.Helper()
	repo := d.p.Path
	seed := fixtureSeed(t, target)
	remote, baseline := t.TempDir(), seed.base
	copyGit(t, repo, seed.checkout)
	copyGit(t, remote, seed.remote)
	issue := github.Issue{ID: 100, Number: 42, Eligible: true, Title: "Implement change"}
	if target != "main" {
		issue.Body = "Target branch: " + target
	}
	protectCheckout(t, repo)
	src := &offlineSource{issue: issue, target: target, baseline: baseline}
	c := &offlineCoder{t: t, source: src, observer: openOfflineStore(t, d.home), remote: remote}
	d.source = src
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		c.starts++
		c.task = task
		path := task.Workspace
		env, err := d.workspaceEnv(ctx, task, "implement", path, nil, func(dir, ref string) error {
			return c.fetchCommand(ctx, dir, task.Target, ref).Run()
		})
		if err == nil {
			checkCoderRoots(ctx, t, env, path, d.tree(task.Issue).Repository)
		}
		if err != nil || task.BaselineSHA != src.baseline {
			t.Fatalf("incorrect workspace reservation: %v", err)
		}
		return c, nil
	}
	return d, c
}

func TestOfflineIssueToPullRequest(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"main", "release/1.5"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			d, c := acceptanceFixture(t, target)
			c.after = func(c *offlineCoder) {
				if target == "main" || c.turns == 2 {
					c.publish()
				}
			}
			var first store.Task
			for poll := range 10 {
				results, err := d.poll(t.Context(), 0)
				if err != nil || len(results) != 1 || results[0] != (Result{Issue: 42, Phase: "Reviewing", PullRequest: 7}) {
					t.Fatalf("poll %d: %+v %v", poll, results, err)
				}
				task, err := c.observer.Task(t.Context(), d.p.ID, 42)
				if err != nil || task.Pending || task.HeadSHA != c.source.pr.HeadSHA || task.Branch != "topic" || task.Target != target || task.PullRequest != 7 {
					t.Fatalf("missing verified revision %+v %v", task, err)
				}
				if poll == 0 {
					first = task
				}
				if task.ID != first.ID || task.RunID != first.RunID || task.Version != first.Version {
					t.Fatal("replayed issue changed task or run")
				}
			}
			if c.starts != 1 || c.closes != 1 || c.writes != 1 || c.turns != first.Turns {
				t.Fatal("duplicate dispatch, writes or missed shutdown")
			}
			if acceptanceGit(t, d.p.Path, "--no-optional-locks", "status", "--porcelain") != "" || acceptanceGit(t, d.p.Path, "branch", "--show-current") != "main" {
				t.Fatal("developer checkout changed")
			}
		})
	}
}

func TestOfflineStopConditions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reason          string
		before                func(*offlineSource)
		after                 func(*offlineCoder)
		starts, turns, writes int
	}{
		{"revoked before launch", "authorization", func(s *offlineSource) { s.revoked = true }, nil, 0, 0, 0},
		{"revoked after turn", "authorization", nil, func(c *offlineCoder) { c.source.revoked = true }, 1, 1, 0},
		{"ambiguous before launch", "ambiguous", func(s *offlineSource) { s.ambiguous = true }, nil, 0, 0, 0},
		{"ambiguous after push", "ambiguous", nil, func(c *offlineCoder) { c.publish(); c.source.ambiguous = true }, 1, 1, 1},
		{"write not yet visible", "uncertain", nil, func(c *offlineCoder) { c.publish(); c.source.pr = nil }, 1, 1, 1},
		{"continuation limit", "turn_limit", nil, nil, 1, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, c := acceptanceFixture(t, "main")
			if tc.before != nil {
				tc.before(c.source)
			}
			c.after = tc.after
			for range 2 {
				results, err := d.poll(t.Context(), 0)
				if err != nil || len(results) != 1 || results[0] != (Result{Issue: 42, Phase: "Blocked", Reason: tc.reason}) {
					t.Fatalf("unexpected result %+v %v", results, err)
				}
			}
			if c.starts != tc.starts || c.closes != tc.starts || c.turns != tc.turns || c.writes != tc.writes {
				t.Fatalf("starts=%d closes=%d turns=%d writes=%d", c.starts, c.closes, c.turns, c.writes)
			}
		})
	}
}

func TestOfflineLateEvidence(t *testing.T) {
	t.Parallel()
	d, c := acceptanceFixture(t, "main")
	c.after = func(c *offlineCoder) { c.publish(); c.source.ambiguous = true }
	r, err := d.poll(t.Context(), 42)
	if err != nil || len(r) != 1 || r[0].Reason != "ambiguous" {
		t.Fatal(r, err)
	}
	c.source.ambiguous = false
	for range 9 {
		r, err = d.poll(t.Context(), 42)
		if err != nil || len(r) != 1 || r[0].Phase != "Reviewing" || r[0].PullRequest != 7 {
			t.Fatal(r, err)
		}
	}
	if c.starts != 1 || c.turns != 1 || c.writes != 1 {
		t.Fatal("restarted writer on late evidence")
	}
}

func TestOfflineRejectChangedEvidence(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"moved", "paused", "cancelled", "revoked", "updated target"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			d, c, task := ambiguousImplementation(t, "main")
			ctx := t.Context()
			switch scenario {
			case "moved":
				acceptanceGit(t, task.Workspace, "commit", "--allow-empty", "-m", "different head")
				c.source.pr.HeadSHA = acceptanceGit(t, task.Workspace, "rev-parse", "HEAD")
			case "paused", "cancelled":
				if _, err := c.observer.SetControls(ctx, task, scenario == "paused", scenario == "cancelled"); err != nil {
					t.Fatal(err)
				}
			case "revoked":
				c.source.revoked = true
			case "updated target":
				c.source.issue.Body = "Target branch: other"
			}
			r, err := d.poll(ctx, 0)
			if err != nil || len(r) != 1 || r[0].Phase != "Blocked" || r[0].PullRequest != 0 {
				t.Fatal(r, err)
			}
			if c.starts != 0 || c.turns != 0 || c.writes != 0 {
				t.Fatal("restarted writer on conflicting evidence")
			}
		})
	}
}

type resumedCoder struct{ *offlineCoder }

func (c resumedCoder) Open(_ context.Context, prior *agent.Reference, _ func(context.Context, agent.Reference) error) (agent.Reference, error) {
	if prior == nil || prior.ID != "session-A" || prior.Workspace != c.task.Workspace || prior.Role != agent.Coder || prior.Options["mode"] != "native" {
		c.t.Fatal("wrong restored Coder")
	}
	return *prior, nil
}

func (c resumedCoder) Prompt(ctx context.Context, text string) (agent.Turn, error) {
	t, err := c.observer.Task(ctx, c.task.ProjectID, c.task.Issue)
	if err != nil || t.RunID != c.task.RunID || t.SessionID != "session-A" || t.Turns != 1 || !strings.Contains(text, "Continue the same task") {
		c.t.Fatal("missing continuation reservation")
	}
	c.after(c.offlineCoder)
	return agent.Turn{StopReason: "end_turn"}, nil
}

func TestResumeInterruptedCoding(t *testing.T) {
	t.Parallel()
	d, c := acceptanceFixture(t, "main")
	ctx := t.Context()
	interrupted, cancel := context.WithCancel(ctx)
	c.after = func(*offlineCoder) { cancel() }
	if _, err := d.claim(interrupted, &candidate{issue: c.source.issue}); err != nil {
		t.Fatal(err)
	}
	task, err := d.db.Task(ctx, d.p.ID, 42)
	if err != nil || task.Reason != "interrupted" {
		t.Fatal(task, err)
	}
	d = reopenPoll(t, d)
	if got, err := d.run(ctx, 42, Resume{}); err != nil || len(got) != 1 || got[0].InterruptedRun != task.RunID {
		t.Fatal(got, err)
	}
	reject := func(id int64, sha string) {
		t.Helper()
		if _, err := d.resumeCoding(ctx, 42, id, sha); err == nil {
			t.Fatal("unsafe resume")
		}
	}
	reject(task.RunID+1, task.BaselineSHA)
	reject(task.RunID, strings.Repeat("0", 40))
	c.source.revoked = true
	reject(task.RunID, task.BaselineSHA)
	c.source.revoked = false
	c.source.baseline = strings.Repeat("0", 40)
	reject(task.RunID, task.BaselineSHA)
	c.source.baseline = task.BaselineSHA
	c.source.pr = &github.PullRequest{Number: 7}
	reject(task.RunID, task.BaselineSHA)
	c.source.pr = nil
	dirty := filepath.Join(task.Workspace, "extra")
	if err := os.WriteFile(dirty, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	reject(task.RunID, task.BaselineSHA)
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	c.after = (*offlineCoder).publish
	start := d.start
	d.start = func(ctx context.Context, active store.Task) (coder, error) {
		if _, err := start(ctx, active); err != nil {
			return nil, err
		}
		return resumedCoder{c}, nil
	}
	out, err := d.resumeCoding(ctx, 42, task.RunID, task.BaselineSHA)
	if err != nil || out.Phase != "Reviewing" || out.PullRequest != 7 || c.writes != 1 {
		t.Fatal(out, err)
	}
	reject(task.RunID, task.BaselineSHA)
	if _, err := d.db.ResumeCoding(ctx, task); err == nil {
		t.Fatal("stale writer")
	}
}

// Compare the entire fixture metadata, including loose objects, refs, index,
// worktree registrations and reflogs, even when the visible HEAD is unchanged.
func protectCheckout(t *testing.T, dir string) {
	t.Helper()
	type metadata struct {
		contents string
		modified time.Time
		mode     fs.FileMode
	}
	snapshot := func() map[string]metadata {
		files := map[string]metadata{}
		root := os.DirFS(filepath.Join(dir, ".git"))
		err := fs.WalkDir(root, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			data, err := fs.ReadFile(root, path)
			files[path] = metadata{string(data), info.ModTime(), info.Mode()}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	before := snapshot()
	t.Cleanup(func() {
		after := snapshot()
		for path, want := range before {
			got, ok := after[path]
			switch {
			case !ok:
				t.Errorf("developer Git metadata removed: %q", path)
			case got.contents != want.contents:
				t.Errorf("developer Git metadata contents changed: %q", path)
			case got.mode != want.mode || got.modified != want.modified:
				t.Errorf("developer Git metadata mode or mtime changed: %q", path)
			}
		}
		for path := range after {
			if _, ok := before[path]; !ok {
				t.Errorf("developer Git metadata added: %q", path)
			}
		}
	})
}

func checkCoderRoots(ctx context.Context, t *testing.T, env []string, path, repo string) {
	t.Helper()
	admin := fixtureGit(ctx, t, path, "rev-parse", "--absolute-git-dir")
	if len(env) != 2 || env[0] != "BATONIC_MANAGED_GIT_DIR="+repo || env[1] != "BATONIC_CODER_GIT_DIR="+admin {
		t.Fatal("incorrect coding roots")
	}
}

// Replay only the issue feed, without polling tracked pull requests.
func (d dispatcher) poll(ctx context.Context, number int64) ([]Result, error) {
	return newScheduler(d.cfg.Scheduler.Global).scan(ctx, d, number, nil)
}

// Exercise the crash window before Finish commits the observed outcome.
func (d dispatcher) implement(ctx context.Context, i platform.Issue, t *store.Task) store.Outcome {
	target, err := d.codingTarget(ctx, i)
	var baseline string
	if err == nil {
		baseline, err = d.source.BranchSHA(ctx, d.p.Repository, target)
	}
	if err != nil {
		return blocked("uncertain")
	}
	return d.beginCoding(ctx, i, t, target, baseline)
}

func TestSameIssueAcrossProjects(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	first, a := acceptanceFixture(t, "main")
	p, err := first.db.Find(ctx, first.p.Path)
	if err != nil {
		t.Fatal(err)
	}
	p.ID, p.Path, p.Repository, p.RepositoryID = 0, t.TempDir(), "org/other", 2
	p.ID, err = first.db.Register(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	second, b := projectFixture(t, dispatcher{db: first.db, home: first.home, cfg: first.cfg, p: githubProject(p)}, "release/1.5")
	a.after, b.after = (*offlineCoder).publish, (*offlineCoder).publish
	for _, d := range []dispatcher{first, second} {
		if err := os.WriteFile(filepath.Join(d.p.Path, "change.txt"), []byte(d.p.Repository), 0600); err != nil {
			t.Fatal(err)
		}
		reviewPass(t, d, "Reviewing")
	}
	one, two := recoveryTask(t, first), recoveryTask(t, second)
	if one.ID == two.ID || one.RunID == two.RunID || one.Workspace == two.Workspace || one.Target != "main" || two.Target != "release/1.5" {
		t.Fatalf("tasks not isolated: %+v %+v", one, two)
	}
	for _, d := range []dispatcher{first, second} {
		data, err := os.ReadFile(filepath.Join(d.p.Path, "change.txt"))
		if err != nil || string(data) != d.p.Repository || acceptanceGit(t, d.p.Path, "branch", "--show-current") != "main" {
			t.Fatalf("checkout changed for %s: %v", d.p.Repository, err)
		}
	}
}

func TestOpenIssueAfterReleaseMerge(t *testing.T) {
	t.Parallel()
	d, c := acceptanceFixture(t, "release/1.5")
	c.after = (*offlineCoder).publish
	reviewPass(t, d, "Reviewing")
	d, g, before := withGates(d, recoveryTask(t, d))
	g.r.Merged, g.r.MergedByType = true, "User"
	if r := reviewPass(t, d, "Done"); r.IssueState != "OPEN" {
		t.Fatal(r)
	}
	// The still eligible issue reappears after restart.
	d = reopenPoll(t, d)
	reviewPass(t, d, "Done")
	after := recoveryTask(t, d)
	if after.ID != before.ID || after.RunID != before.RunID || after.Target != "release/1.5" || after.IssueState != "open" || after.Phase != "Done" || c.starts != 1 || c.writes != 1 {
		t.Fatalf("unexpected replay: %+v starts=%d writes=%d", after, c.starts, c.writes)
	}
}
