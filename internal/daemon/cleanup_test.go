package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workspace"
)

func TestCleanup(t *testing.T) {
	t.Parallel()
	remote, base := offlineRemote(t, "main")
	for _, scenario := range []string{"clean", "coding only", "after repair", "never", "dirty coding", "dirty review", "unmanaged review", "unmerged", "stale head", "wrong branch", "wrong coding path", "wrong review path", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			var d dispatcher
			d.p.ID, d.p.Path, d.p.CoderID = 1, t.TempDir(), 4
			d.p.Host, d.p.Repository, d.p.RepositoryID = "github.com", "org/project", 1
			d.cfg.Workspace.Root = filepath.Join(t.TempDir(), "workspaces")
			d.cfg.Workspace.Cleanup = "on_merge"
			repo := d.p.Path
			acceptanceGit(t, repo, "init", "--template=", "-b", "main")
			acceptanceGit(t, repo, "commit", "--allow-empty", "-m", "baseline")
			developerHead := acceptanceGit(t, repo, "rev-parse", "HEAD")

			dirty := func(dir string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, "personal"), []byte("local changes"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			checkDirty := func(dir string) {
				t.Helper()
				if data, err := os.ReadFile(filepath.Join(dir, "personal")); err != nil || string(data) != "local changes" {
					t.Fatalf("lost local changes in %s: %v", dir, err)
				}
			}
			dirty(repo)
			acceptanceGit(t, repo, "add", "personal")
			// Seed the legacy registration before taking the checkout snapshot.
			if scenario == "unmanaged review" {
				legacy := filepath.Join(d.cfg.Workspace.Root, "1", "42", "review")
				acceptanceGit(t, repo, "worktree", "add", "--detach", legacy, developerHead)
			}
			protectCheckout(t, repo)
			originalTrees := acceptanceGit(t, repo, "worktree", "list", "--porcelain")
			tree := d.tree(42)
			coding, err := tree.FetchBaseline(ctx, base, func(dir, ref string) error {
				acceptanceGit(t, dir, "fetch", "--no-write-fetch-head", remote, "refs/heads/main:"+ref)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			acceptanceGit(t, coding, "checkout", "-b", "topic")
			acceptanceGit(t, coding, "commit", "--allow-empty", "-m", "implementation")
			head := acceptanceGit(t, coding, "rev-parse", "HEAD")
			task := store.Task{ProjectID: d.p.ID, Issue: 42, CoderID: d.p.CoderID, PullRequest: 7, Phase: "Done", Workspace: coding, RunWorkspace: coding, Branch: "topic", HeadSHA: head}
			revision := github.Revision{Merged: true, HeadSHA: head, IssueState: "OPEN"}
			paths := []string{coding}
			if scenario != "coding only" {
				tree.Role = workspace.Review
				task.ReviewSHA = head
				if scenario == "after repair" {
					task.ReviewSHA = base
				}
				review, err := tree.ReviewPath(ctx, task.ReviewSHA)
				if err != nil {
					t.Fatal(err)
				}
				if scenario != "unmanaged review" {
					if _, err := tree.Prepare(ctx, workspace.Revision{SHA: task.ReviewSHA}); err != nil {
						t.Fatal(err)
					}
				}
				if scenario != "after repair" {
					task.RunWorkspace = review
				}
				paths = append(paths, review)
			}
			remove := false
			switch scenario {
			case "clean", "coding only", "after repair":
				remove = true
			case "never":
				d.cfg.Workspace.Cleanup = "never"
			case "dirty coding":
				dirty(coding)
			case "dirty review":
				dirty(task.RunWorkspace)
			case "unmerged":
				revision.Merged = false
			case "stale head":
				revision.HeadSHA = base
			case "wrong branch":
				task.Branch = "other"
			case "wrong coding path":
				task.Workspace = repo
			case "wrong review path":
				task.RunWorkspace = repo
			case "cancelled":
				task.Cancelled = true
			}
			message := d.cleanup(ctx, task, revision)
			if strings.Contains(message, "removed") != remove || strings.Contains(message, "retained") == remove || strings.Contains(message, repo) || strings.Contains(message, d.cfg.Workspace.Root) {
				t.Fatalf("unexpected cleanup message %q", message)
			}
			for _, path := range paths {
				if _, err := os.Stat(path); remove && !os.IsNotExist(err) || !remove && err != nil {
					t.Fatalf("cleanup %q, stat %s: %v", message, path, err)
				}
			}
			checkDirty(repo)
			if acceptanceGit(t, repo, "worktree", "list", "--porcelain") != originalTrees {
				t.Fatal("developer worktree list changed")
			}
			if scenario == "dirty coding" {
				checkDirty(coding)
			}
			if scenario == "dirty review" {
				checkDirty(task.RunWorkspace)
			}
			if acceptanceGit(t, repo, "branch", "--show-current") != "main" || acceptanceGit(t, repo, "rev-parse", "HEAD") != developerHead || acceptanceGit(t, tree.Repository, "rev-parse", "refs/heads/topic") != head {
				t.Fatal("cleanup altered the checkout or local branches")
			}
		})
	}
}
