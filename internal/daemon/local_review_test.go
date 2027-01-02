package daemon

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/zalando/go-keyring"
)

type localTracking struct{ *offlineTracking }

func (l localTracking) ObservePullRequest(ctx context.Context, repo string, issue, pr, reviewer int64, target, branch string) (github.Revision, error) {
	if reviewer != 0 {
		l.t.Fatal("unexpected native reviewer")
	}
	rev, e := l.offlineTracking.ObservePullRequest(ctx, repo, issue, pr, 23, target, branch)
	rev.Verdict = "APPROVED"
	return rev, e
}

type localPeer struct{ *offlineFollowup }

func (p localPeer) Prompt(_ context.Context, text string) (agent.Turn, error) {
	if !strings.Contains(text, p.run.HeadSHA) || strings.Contains(text, "gh pr") || strings.Contains(text, "glab api") {
		p.t.Fatal("wrong prompt")
	}
	s := fmt.Sprintf("PASS %d %s", p.run.RunID, p.run.HeadSHA)
	if p.run.RepairRounds == 0 {
		s = fmt.Sprintf("CHANGES %d %s 1:tests", p.run.RunID, p.run.HeadSHA)
	}
	return agent.Turn{StopReason: "end_turn", Message: s}, nil
}

func TestLocalReviewLifecycle(t *testing.T) {
	for _, mode := range []store.Identity{store.Personal, store.SingleBot} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			d := offlineProject(t)
			d.home = t.TempDir()
			d.db = openOfflineStore(t, d.home)
			p := store.Project{Path: d.p.Path, Host: d.p.Host, Repository: d.p.Repository, RepositoryID: 1, OwnerID: 2, OwnerLogin: "owner", AuthorName: "Fixture", AuthorEmail: "test@example.org", Identity: mode, Coder: store.App{BotID: 2, BotLogin: "owner"}}
			if mode == store.SingleBot {
				p.Coder = store.App{AppID: 3, BotID: 4, InstallationID: 5, Slug: "coder", BotLogin: "coder[bot]", KeyRef: "github.com/2/3/Coder"}
			}
			var err error
			p.ID, err = d.db.Register(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			d.p = githubProject(p)
			d.cfg, err = config.Load(d.home, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			d.cfg.Review.Session = "fresh"
			d, c := projectFixture(t, d, "main")
			seedReview(ctx, t, d, c)
			d, r := trackingFixture(t, d, c)
			d.remote = localTracking{r}
			starts := 0
			d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
				starts++
				peer := &offlineFollowup{offlineTracking: r, run: run, ref: agent.Reference{Agent: run.Agent, Workspace: path, Role: agent.Reviewer, ID: fmt.Sprint("local-", run.RunID)}}
				if purpose == "review" {
					if path == run.Workspace {
						t.Fatal("shared worktree")
					}
					return localPeer{peer}, nil
				}
				peer.ref.Role = agent.Coder
				peer.ref.ID = "session-A"
				peer.restore = true
				peer.ref.Options = map[string]string{"mode": "native"}
				peer.onRepair = peer.publishRepair
				return peer, nil
			}
			if got := reviewPass(t, d, "Reviewing"); got.Verdict != "LOCAL_CHANGES" {
				t.Fatal(got)
			}
			d.db = openOfflineStore(t, d.home)
			reviewPass(t, d, "Reviewing")
			current, e := d.db.Task(ctx, p.ID, 42)
			if e != nil || current.RepairRounds != 1 {
				t.Fatal(current, e)
			}
			if v, _, e := d.db.LocalReview(ctx, current); e != nil || v != "" {
				t.Fatal("stale result", v, e)
			}
			if got := reviewPass(t, d, "Reviewing"); got.Verdict != "LOCAL_PASS" {
				t.Fatal(got)
			}
			r.ci.State = "passed"
			d.db = openOfflineStore(t, d.home)
			reviewPass(t, d, "AwaitingMerge")
			reviewPass(t, d, "AwaitingMerge")
			h, e := store.ReadHistory(ctx, d.home, 42, 10)
			if e != nil || len(h) != 4 || h[0].LocalReview != "pass" || h[2].LocalReview != "changes" || starts != 3 {
				t.Fatal(h, e, starts)
			}
		})
	}
}

func TestLocalGitLabReview(t *testing.T) {
	t.Run("fresh", func(t *testing.T) { localGitLabReview(t, false) })
	t.Run("resume", func(t *testing.T) { localGitLabReview(t, true) })
}

func localGitLabReview(t *testing.T, resume bool) {
	ctx := t.Context()
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	seed := mainSeed(t)
	f := &labFixture{t: t, base: seed.base, remote: t.TempDir()}
	copyGit(t, f.remote, seed.remote)
	server := httptest.NewServer(f)
	defer server.Close()
	p := offlineLabProject(t, server.URL)
	p.Identity = store.SingleBot
	p.Reviewer = gitlab.Bot{}
	if err := p.Token("Coder").Set("fixture-Coder"); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	db := openOfflineStore(t, home)
	var e error
	p.ID, e = db.RegisterGitLab(ctx, p, "")
	if e != nil {
		t.Fatal(e)
	}
	cfg, e := config.Load(home, p.ID)
	if e != nil {
		t.Fatal(e)
	}
	cfg.GitLab.Trigger.Labels = []string{"implement"}
	cfg.CI.Mode = "required"
	cfg.Review.Session = "fresh"
	if resume {
		cfg.Review.Session = "resume"
	}
	d, e := gitLabDispatcher(ctx, db, p, home, cfg)
	if e != nil {
		t.Fatal(e)
	}
	c := &offlineCoder{t: t, remote: f.remote, source: &offlineSource{baseline: f.base, target: "main"}}
	task := seedReview(ctx, t, d, c)
	f.mu.Lock()
	f.head = task.HeadSHA
	f.earlierOwnerNote = resume
	f.mu.Unlock()
	if id, err := d.lab.retryRevision(ctx, task); err != nil || id <= 0 {
		t.Fatal("local retry required native approval", id, err)
	}
	stale := task
	stale.HeadSHA = strings.Repeat("a", 40)
	if _, err := d.lab.retryRevision(ctx, stale); err == nil {
		t.Fatal("stale local retry")
	}
	starts := 0
	d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
		starts++
		peer := &offlineFollowup{offlineTracking: &offlineTracking{offlineCoder: c}, run: run, ref: agent.Reference{Agent: run.Agent, Workspace: path, Role: agent.Reviewer, ID: "local", Options: map[string]string{}}}
		if resume && starts == 1 {
			return messagePeer{peer, func(context.Context, string) (agent.Turn, error) {
				return agent.Turn{StopReason: "end_turn", Message: "malformed"}, nil
			}}, nil
		}
		peer.restore = resume
		return localPeer{peer}, nil
	}
	got, e := d.track(ctx, task, 0)
	if resume {
		if e != nil || got.Reason != "review_missing" {
			t.Fatal(got, e)
		}
		blocked, err := db.Task(ctx, p.ID, 42)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.resumeReview(ctx, 42, blocked.RunID, blocked.HeadSHA); err == nil {
			t.Fatal("resumed without new evidence")
		}
		f.mu.Lock()
		f.ownerNote = true
		f.mu.Unlock()
		if _, err = d.resumeReview(ctx, 42, blocked.RunID, blocked.HeadSHA); err != nil {
			t.Fatal(err)
		}
		current, err := db.Task(ctx, p.ID, 42)
		if err != nil || current.SessionID != blocked.SessionID || starts != 2 || current.Turns != 1 {
			t.Fatal(current, err)
		}
		seen, err := db.ReviewInputs(ctx, current)
		if err != nil || len(seen) != 3 || !seen[""] {
			t.Fatal("expected two consumed fingerprints and the observation marker", err)
		}
		v, _, err := db.LocalReview(ctx, current)
		if err != nil || v != "LOCAL_CHANGES" || f.approvals != 0 || f.withdrawals != 0 {
			t.Fatal(v, err)
		}
		return
	}
	if e != nil || got.Verdict != "LOCAL_CHANGES" {
		t.Fatal(got, e)
	}
	db = openOfflineStore(t, home)
	task, e = db.Task(ctx, p.ID, 42)
	if e != nil {
		t.Fatal(e)
	}
	if _, err := d.lab.retryRevision(ctx, task); err == nil {
		t.Fatal("retry despite local receipt")
	}
	v, refs, e := db.LocalReview(ctx, task)
	if e != nil || v != "LOCAL_CHANGES" || refs != "1:tests" || f.approvals != 0 || f.withdrawals != 0 {
		t.Fatal(v, refs, e)
	}
	d, e = gitLabDispatcher(ctx, db, p, home, cfg)
	if e != nil {
		t.Fatal(e)
	}
	d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
		peer := &offlineFollowup{offlineTracking: &offlineTracking{offlineCoder: c}, run: run, ref: agent.Reference{Agent: run.Agent, Workspace: path, Role: agent.Reviewer, ID: "local-2"}}
		if purpose == "review" {
			return localPeer{peer}, nil
		}
		peer.ref.Role = agent.Coder
		peer.ref.ID = "session-A"
		peer.ref.Options = map[string]string{"mode": "native"}
		peer.restore = true
		peer.onRepair = peer.publishRepair
		return labLocalRepair{peer, f}, nil
	}
	for _, want := range []string{"Reviewing", "Reviewing", "AwaitingMerge", "AwaitingMerge"} {
		got, e = d.track(ctx, task, 0)
		if e != nil || got.Phase != want {
			t.Fatal(got, e)
		}
		task, e = db.Task(ctx, p.ID, 42)
		if e != nil || task.RepairRounds != 1 {
			t.Fatal(task, e)
		}
	}
	rows, e := store.ReadStatus(ctx, home, true, 42)
	if e != nil || len(rows) != 1 || rows[0].Review != "local pass" {
		t.Fatal(rows, e)
	}
}

type labLocalRepair struct {
	*offlineFollowup
	lab *labFixture
}

func (p labLocalRepair) Prompt(_ context.Context, text string) (agent.Turn, error) {
	if !strings.Contains(text, "1:tests") || !strings.Contains(text, "CI failed") {
		p.t.Fatal("lost local review or pipeline failure")
	}
	p.onRepair()
	p.lab.mu.Lock()
	p.lab.head = p.source.pr.HeadSHA
	p.lab.reply = true
	p.lab.mu.Unlock()
	return agent.Turn{StopReason: "end_turn"}, nil
}

func TestLocalReviewBoundary(t *testing.T) {
	task := store.Task{RunID: 5, HeadSHA: strings.Repeat("f", 40)}
	for _, s := range []string{"", "APPROVED", "PASS 4 " + task.HeadSHA, "PASS 5 stale", "CHANGES 5 " + task.HeadSHA + " token", "PASS 5 " + task.HeadSHA + "\nPASS 5 " + task.HeadSHA} {
		if v, _ := localResult(task, s); v != "" {
			t.Fatal(s)
		}
	}
	env := localEnvironment(t.TempDir(), []string{"GH_TOKEN=secret", "GITLAB_TOKEN=secret", "GLAB_TOKEN=secret", "BATONIC_AUTH_KEY=secret", "GIT_ASKPASS=secret", "SSH_AUTH_SOCK=secret"})
	if strings.Contains(strings.Join(env, " "), "secret") {
		t.Fatal("credentials inherited")
	}
}
