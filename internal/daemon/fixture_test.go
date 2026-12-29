package daemon

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

// Keep only immutable files from ordinary repositories. Every test gets
// private copies. Git creates all path-bound worktree metadata locally.
type gitSeed struct {
	checkout, remote, objects fs.FS
	base, head                string
}

func snapshotGit(t *testing.T, dir string) fs.FS {
	t.Helper()
	files := fstest.MapFS{}
	root := os.DirFS(dir)
	err := fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		file := &fstest.MapFile{Mode: entry.Type()}
		if !entry.IsDir() {
			file.Data, err = fs.ReadFile(root, name)
		}
		files[name] = file
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func copyGit(t *testing.T, dir string, files fs.FS) {
	t.Helper()
	if err := os.CopyFS(dir, files); err != nil {
		t.Fatal(err)
	}
}

// Capture the remote before creating topic so an implementation fetch
// cannot see the solution. No temporary directory outlives its owner.
func newGitSeed(target string) func(*testing.T) gitSeed {
	var once sync.Once
	var seed gitSeed
	return func(t *testing.T) gitSeed {
		t.Helper()
		once.Do(func() {
			repo := t.TempDir()
			acceptanceGit(t, repo, "init", "--template=", "-b", "main")
			acceptanceGit(t, repo, "commit", "--allow-empty", "-m", "developer checkout")
			remote, base := offlineRemote(t, target)
			snapshot := gitSeed{checkout: snapshotGit(t, repo), remote: snapshotGit(t, remote), base: base}
			c := offlineCoder{t: t, task: store.Task{Workspace: remote}, source: &offlineSource{target: target}}
			c.publish()
			snapshot.head = c.source.pr.HeadSHA
			snapshot.objects = snapshotGit(t, filepath.Join(remote, ".git", "objects"))
			seed = snapshot
		})
		if seed.head == "" {
			t.Fatal("Git fixture initialization failed")
		}
		return seed
	}
}

var mainSeed = newGitSeed("main")
var releaseSeed = newGitSeed("release/1.5")

func fixtureSeed(t *testing.T, target string) gitSeed {
	t.Helper()
	switch target {
	case "main":
		return mainSeed(t)
	case "release/1.5":
		return releaseSeed(t)
	default:
		t.Fatalf("unsupported fixture target %q", target)
		return gitSeed{}
	}
}

// Provision a new bound store for each case. Only portable objects are
// copied. Git creates the linked checkout, index and references locally.
func (seed gitSeed) codingTree(ctx context.Context, t *testing.T, d dispatcher) string {
	t.Helper()
	tree := d.tree(42)
	path, err := tree.CodingPath(ctx, seed.base)
	if err != nil {
		t.Fatal(err)
	}
	if err = tree.Provision(ctx); err != nil {
		t.Fatal(err)
	}
	copyGit(t, filepath.Join(tree.Repository, "objects"), seed.objects)
	fixtureGit(ctx, t, tree.Repository, "update-ref", "refs/batonic/baselines/42", seed.base)
	fixtureWorktree(ctx, t, tree.Repository, path, seed.head, "-b", "topic")
	return path
}

func fixtureWorktree(ctx context.Context, t *testing.T, repo, path, head string, args ...string) {
	t.Helper()
	args = append(args, path, head)
	fixtureGit(ctx, t, repo, append([]string{"worktree", "add"}, args...)...)
	// Each role has a unique directory in this fresh store. Supply the ownership
	// file expected by the production verification and cleanup paths.
	owner := filepath.Join(repo, "worktrees", filepath.Base(path), "batonic")
	if err := os.WriteFile(owner, []byte(path), 0600); err != nil {
		t.Fatal(err)
	}
}

func publishedTree(ctx context.Context, t *testing.T, d dispatcher, c *offlineCoder) string {
	t.Helper()
	seed := fixtureSeed(t, c.source.target)
	if seed.base != c.source.baseline {
		t.Fatal("fixture baseline mismatch")
	}
	path := seed.codingTree(ctx, t, d)
	c.source.pr = &platform.PullRequest{Number: 7, Branch: "topic", Target: c.source.target, HeadSHA: seed.head}
	return path
}

func seedReview(ctx context.Context, t *testing.T, d dispatcher, c *offlineCoder) store.Task {
	t.Helper()
	return recordImplementation(ctx, t, d, c, publishedTree(ctx, t, d, c))
}

func TestReviewFixtureIsolation(t *testing.T) {
	t.Parallel()
	_, a := reviewFixture(t)
	_, b := reviewFixture(t)
	before := b.source.pr.HeadSHA
	acceptanceGit(t, a.task.Workspace, "commit", "--allow-empty", "-m", "first only")
	acceptanceGit(t, a.remote, "branch", "first-only")
	if acceptanceGit(t, b.remote, "branch", "--list", "first-only") != "" || acceptanceGit(t, b.task.Workspace, "rev-parse", "HEAD") != before {
		t.Fatal("fixture repositories share changes")
	}
}
