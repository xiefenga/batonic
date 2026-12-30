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
	seed := mainSeed(t)
	base, head := seed.base, seed.head
	for _, scenario := range []string{"clean", "coding only", "after repair", "never", "dirty coding", "ignored coding", "dirty review", "unmanaged review", "unmerged", "stale head", "wrong branch", "wrong coding path", "wrong review path", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			var d dispatcher
			d.p.ID, d.p.Path, d.p.CoderID = 1, t.TempDir(), 4
			d.p.Host, d.p.Repository, d.p.RepositoryID = "github.com", "org/project", 1
			d.cfg.Workspace.Root = filepath.Join(t.TempDir(), "workspaces")
			d.cfg.Workspace.Cleanup = "on_merge"
			repo := d.p.Path
			copyGit(t, repo, seed.checkout)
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
			coding := seed.codingTree(ctx, t, d)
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
					fixtureWorktree(ctx, t, tree.Repository, review, task.ReviewSHA, "--detach")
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
			case "ignored coding":
				info := filepath.Join(tree.Repository, "info")
				if err := os.MkdirAll(info, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(info, "exclude"), []byte("/personal\n"), 0600); err != nil {
					t.Fatal(err)
				}
				dirty(coding)
				acceptanceGit(t, coding, "check-ignore", "personal")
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
			if scenario == "dirty coding" || scenario == "ignored coding" {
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
