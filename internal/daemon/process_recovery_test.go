package daemon

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/zalando/go-keyring"
)

// Only the temporary store, managed trees and simulated platform survive.
// Each stage exits without closing SQLite or running deferred cleanup.
func TestProcessRecovery(t *testing.T) {
	remote, base := offlineRemote(t, "main")
	for _, provider := range []string{"github", "gitlab"} {
		for name, stages := range map[string][]string{
			"coding": {"coding", "dirty"},
			"push":   {"push", "unlinked", "revoked"},
			"linked": {"claim", "creation", "review", "ci", "repair", "repaired", "merge", "done"},
		} {
			t.Run(provider+"/"+name, func(t *testing.T) {
				t.Parallel()
				f := &labFixture{t: t, base: base, pendingCI: true}
				var home, repo string
				if provider == "gitlab" {
					server := httptest.NewServer(f)
					defer server.Close()
					p := offlineLabProject(t, server.URL)
					home, repo = t.TempDir(), p.Path
					db := openOfflineStore(t, home)
					if _, err := db.RegisterGitLab(t.Context(), p, ""); err != nil {
						t.Fatal(err)
					}
				} else {
					d := offlineProject(t)
					home, repo = d.home, d.p.Path
				}
				head := "-"
				for _, stage := range stages {
					cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRecoveryChild$", "--", "restart", provider, home, repo, remote, base, head, stage)
					out, err := cmd.CombinedOutput()
					var exit *exec.ExitError
					if !errors.As(err, &exit) || exit.ExitCode() != 77 {
						t.Fatalf("%s: %v\n%s", stage, err, out)
					}
					f.mu.Lock()
					switch stage {
					case "creation", "push", "repair":
						data, e := os.ReadFile(filepath.Join(home, "head"))
						if e != nil {
							f.mu.Unlock()
							t.Fatal(e)
						}
						head = string(data)
						f.head, f.pushedOnly = head, stage == "push"
					case "review":
						f.pendingCI, f.approved = false, true
					case "unlinked":
						f.revoked, f.revocation = true, "revoke"

					case "repaired":
						f.merged = true
					}
					f.mu.Unlock()
				}
			})
		}
	}
}

func TestRecoveryChild(t *testing.T) {
	if len(os.Args) < 9 || os.Args[len(os.Args)-8] != "restart" {
		return
	}
	a := os.Args[len(os.Args)-7:]
	provider, home, repo, remote, base, head, stage := a[0], a[1], a[2], a[3], a[4], a[5], a[6]
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db := openOfflineStore(t, home)
	cfg, err := config.Load(home, 1)
	check(err)
	cfg.CI.Mode = "required"
	cfg.Workspace.Cleanup = "never"
	src := &offlineSource{target: "main", baseline: base, issue: platform.Issue{ID: 100, Number: 42, Eligible: true}}
	d := dispatcher{db: db, cfg: cfg, home: home, source: src}
	if provider == "gitlab" {
		keyring.MockInit()
		p, err := db.FindGitLab(ctx, repo)
		check(err)
		check(p.Token("Coder").Set("fixture-Coder"))
		cfg.GitLab.Trigger.Labels = []string{"implement"}
		d, err = gitLabDispatcher(ctx, db, p, home, cfg)
		check(err)
	} else {
		p, err := db.Find(ctx, repo)
		check(err)
		d.p = githubProject(p)
		src.revoked = stage == "revoked"
		if stage == "unlinked" || src.revoked {
			d.source = pushedSource{src, head}
		} else if head != "-" {
			src.pr = &platform.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: head}
		}
		g := &gates{r: platform.Revision{HeadSHA: head, BaseSHA: base, IssueState: "OPEN"}, ci: platform.CI{HeadSHA: head, State: "failed"}}
		if stage == "review" {
			g.ci.State = "pending"
		}
		if stage == "ci" || stage == "repair" {
			g.r.Verdict = "APPROVED"
		}
		if stage == "merge" || stage == "done" {
			g.r.Merged, g.r.MergedByType = true, "User"
		}
		d.remote = g
	}
	if stage == "claim" || stage == "coding" || stage == "push" {
		_, created, err := d.claimTask(ctx, 42)
		check(err)
		if !created {
			t.Fatal("duplicate claim")
		}
		if stage == "claim" {
			os.Exit(77)
		}
	}
	if stage == "repaired" {
		check(db.RecoverOwners(ctx, func(key string) bool { return key == "fixture-group" }))
	}
	task := recoveryTask(t, d)
	crash := func() {
		active, err := db.Task(ctx, d.p.ID, 42)
		check(err)
		if active.Turns != 1 || t.Failed() {
			t.Fatal("duplicate turn")
		}
		if stage == "coding" {
			check(os.WriteFile(filepath.Join(active.Workspace, "edits"), []byte("unfinished"), 0600))
			os.Exit(77)
		}
		if stage == "review" {
			if active.SessionID != "review-A" {
				t.Fatal("wrong reviewer")
			}
			if d.lab != nil {
				check(db.RecordApproval(ctx, active, 73, d.p.ReviewerID))
			}
		} else {
			if active.SessionID != "session-A" || active.Options["mode"] != "native" {
				t.Fatal("wrong coder")
			}
			if stage == "repair" {
				check(os.WriteFile(filepath.Join(active.Workspace, "change.txt"), []byte("repaired\n"), 0600))
				fixtureGit(ctx, t, active.Workspace, "commit", "-am", "repair")
				head = fixtureGit(ctx, t, active.Workspace, "rev-parse", "HEAD")
			} else {
				c := offlineCoder{t: t, task: active, source: src}
				c.publishCommit(ctx)
				head = src.pr.HeadSHA
			}
			check(os.WriteFile(filepath.Join(home, "head"), []byte(head), 0600))
		}
		// Lose the repair supervisor before cleanup. Earlier stages lose
		// only the dispatcher after recording the fixture peer exit.
		if stage != "repair" {
			check(db.ConfirmExit(ctx, active))
		}
		os.Exit(77)
	}
	d.start = func(ctx context.Context, active store.Task) (coder, error) {
		if !task.Pending || active.RunID != 1 {
			t.Fatal("unexpected implementation")
		}
		c := &offlineCoder{t: t, task: active, source: src, remote: remote, observer: db, after: func(*offlineCoder) { crash() }}
		_, err := d.tree(42).FetchBaseline(ctx, base, func(dir, ref string) error { return c.fetchCommand(ctx, dir, "main", ref).Run() })
		return c, err
	}
	d.follow = func(_ context.Context, active store.Task, purpose, path string) (coder, error) {
		if purpose != stage {
			t.Fatal("unexpected followup", purpose)
		}
		if stage == "repair" {
			check(db.RecordTree(ctx, active, "fixture-group"))
		}
		return &crashPeer{t: t, active: active, path: path, crash: crash}, nil
	}
	poll := func(want string) store.Task {
		t.Helper()
		res, err := d.pollTask(ctx, task, 0)
		if err != nil || res.Phase != want {
			t.Fatalf("expected %s, got %+v %v", want, res, err)
		}
		saved, err := db.Task(ctx, d.p.ID, 42)
		check(err)
		return saved
	}
	switch stage {
	case "revoked":
		task = poll("Blocked")
		if task.Reason != "authorization" || task.RunID != 1 || task.RepairRounds != 0 {
			t.Fatal(task)
		}
	case "dirty", "unlinked":
		task = poll("Blocked")
		if stage == "dirty" {
			data, err := os.ReadFile(filepath.Join(task.Workspace, "edits"))
			check(err)
			if string(data) != "unfinished" || task.Reason != terminationUnconfirmed {
				t.Fatal("lost edits or writer reservation")
			}
		} else if task.Reason != "uncertain" || task.HeadSHA != head || task.PullRequest != 0 {
			t.Fatal(task)
		}
		if again := poll("Blocked"); again.Version != task.Version || again.RunID != 1 {
			t.Fatal("replayed write")
		}
	case "creation", "coding", "push", "repair":
		poll("prompt must interrupt")
	case "review":
		task = poll("Reviewing")
		if task.HeadSHA != head || task.PullRequest != 7 || task.RunID != 1 || task.CIState != "pending" {
			t.Fatal("lost linkage")
		}
		poll("prompt must interrupt")
	case "ci":
		task = poll("Reviewing")
		if !task.Reviewed || task.RunID != 2 || task.CIState != "failed" || task.ReviewSHA != head || task.RepairRounds != 0 {
			t.Fatal(task)
		}
	case "repaired":
		task = poll("Reviewing")
		if task.RunID != 3 || task.RepairRounds != 1 || task.HeadSHA != head {
			t.Fatal(task)
		}
	case "merge":
		rev, err := d.revision(ctx, task)
		check(err)
		if !rev.Merged || rev.HeadSHA != head {
			t.Fatal("missing merge")
		}
	case "done":
		task = poll("Done")
		data, err := os.ReadFile(filepath.Join(task.Workspace, "change.txt"))
		check(err)
		if string(data) != "repaired\n" || task.RunID != 3 || task.RepairRounds != 1 {
			t.Fatal("lost work or duplicate repair")
		}
	default:
		t.Fatal(stage)
	}
	if !t.Failed() {
		os.Exit(77)
	}
}

type crashPeer struct {
	t      *testing.T
	active store.Task
	path   string
	crash  func()
}

func (p *crashPeer) Open(ctx context.Context, prior *agent.Reference, save func(context.Context, agent.Reference) error) (agent.Reference, error) {
	if p.active.Phase == "Repairing" {
		if prior == nil || prior.ID != "session-A" || prior.Role != agent.Coder || prior.Workspace != p.path || prior.Options["mode"] != "native" {
			p.t.Fatal("wrong repair binding")
		}
		return *prior, nil
	}
	if prior != nil {
		p.t.Fatal("unexpected reviewer reuse")
	}
	ref := agent.Reference{Agent: p.active.Agent, Role: agent.Reviewer, Workspace: p.path, ID: "review-A"}
	return ref, save(ctx, ref)
}
func (p *crashPeer) Prompt(context.Context, string) (agent.Turn, error) {
	p.crash()
	return agent.Turn{}, nil
}
func (p *crashPeer) Close() error { return nil }
