package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConcurrentProvision(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	tree := ManagedTree(root, 1, 42, 7, "github.com", "org/project")
	results := make(chan error, 6)
	for i := range cap(results) {
		other := tree
		other.Issue += int64(i)
		go func() { results <- other.Provision(ctx) }()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		return
	}
	command(t, tree.Repository, "symbolic-ref", "HEAD", "refs/heads/local")
	tree.Issue++
	if err := tree.Provision(ctx); err != nil {
		t.Fatal(err)
	}
	if command(t, tree.Repository, "symbolic-ref", "HEAD") != "refs/heads/local" {
		t.Fatal("repository reinitialized")
	}
	other := ManagedTree(root, 2, 42, 7, "github.com", "org/project")
	if err := other.Provision(ctx); err != nil || sameDir(tree.Repository, other.Repository) {
		t.Fatal("projects shared metadata", err)
	}
	for _, foreign := range []Tree{ManagedTree(root, 1, 42, 8, "github.com", "org/project"), ManagedTree(root, 1, 42, 7, "github.com", "org/other")} {
		if foreign.Provision(ctx) == nil {
			t.Fatal("accepted foreign repository")
		}
	}
}

func TestRejectUnsafeStore(t *testing.T) {
	for _, name := range []string{"foreign", "empty", "marker", "config", "HEAD", "alternates", "http-alternates", "symlink", "nested link", "nested checkout", "inside bare", "damaged blob", "hard-linked blob"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			tree := ManagedTree(root, 1, 42, 7, "github.com", "org/project")
			dir := tree.Repository
			link := func(path string) {
				if err := os.Symlink(t.TempDir(), path); err != nil {
					t.Skipf("cannot create symlink: %v", err)
				}
			}
			switch name {
			case "foreign":
				command(t, root, "init", "--bare", dir)
			case "empty":
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
					t.Fatal(err)
				}
				link(dir)
			case "nested checkout":
				command(t, root, "init")
			case "inside bare":
				command(t, root, "init", "--bare")
			default:
				if err := tree.Provision(ctx); err != nil {
					t.Fatal(err)
				}
				switch name {
				case "damaged blob", "hard-linked blob":
					checkUnsafeBlob(t, tree, name == "hard-linked blob")
					return
				case "marker":
					write(t, dir, "batonic", "foreign")
				case "config":
					write(t, dir, "config", "[core]\n bare = true\n")
				case "HEAD":
					write(t, dir, "HEAD", "bad")
				case "nested link":
					link(filepath.Join(dir, "objects", "ab"))
				default:
					write(t, filepath.Join(dir, "objects", "info"), name, "../other")
				}
			}
			if err := tree.Provision(ctx); err == nil {
				t.Fatal("accepted unsafe repository")
			}
			if name == "marker" {
				checkFile(t, dir, "batonic", "foreign")
			}
			if name == "empty" || name == "foreign" || name == "symlink" {
				if _, err := os.Lstat(filepath.Join(dir, "batonic")); !os.IsNotExist(err) {
					t.Fatal("adopted foreign path")
				}
			}
		})
	}
}

func TestLegacyTree(t *testing.T) {
	legacy, rev := fixture(t)
	path := prepare(t, legacy, rev)
	tree := ManagedTree(legacy.Root, 1, 42, 7, "github.com", "org/project")
	if _, err := tree.FetchBaseline(t.Context(), rev.SHA, func(string, string) error { t.Fatal("unexpected fetch"); return nil }); err == nil {
		t.Fatal("accepted legacy worktree")
	}
	if _, err := tree.Inspect(t.Context(), rev.SHA); err == nil || tree.Remove(t.Context(), rev) == nil {
		t.Fatal("adopted legacy worktree")
	}
	checkFile(t, path, "tracked", "original\n")
	if !strings.Contains(command(t, legacy.Repository, "worktree", "list"), "coding") {
		t.Fatal("removed original registration")
	}
}

// Make the blob reachable through a tagged tree, even though this bare
// repository has no branch yet. Only the damaged case should fail Git fsck.
func checkUnsafeBlob(t *testing.T, tree Tree, linked bool) {
	t.Helper()
	checkout, rev := fixture(t)
	dir := tree.Repository
	sha := command(t, checkout.Repository, "rev-parse", "HEAD:tracked")
	source := filepath.Join(checkout.Repository, ".git", "objects", sha[:2], sha[2:])
	dest := filepath.Join(dir, "objects", sha[:2], sha[2:])
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		t.Fatal(err)
	}
	if linked {
		if err := os.Link(source, dest); err != nil {
			t.Skipf("hard links unavailable: %v", err)
		}
	} else {
		// Store a different valid compressed object at the expected hash path.
		other := command(t, checkout.Repository, "rev-parse", "HEAD:.gitignore")
		data, err := os.ReadFile(filepath.Join(checkout.Repository, ".git", "objects", other[:2], other[2:]))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dest, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	command(t, dir, "update-index", "--add", "--cacheinfo", "100644,"+sha+",tracked")
	command(t, dir, "update-ref", "refs/tags/snapshot", command(t, dir, "write-tree"))
	if linked {
		command(t, dir, "fsck", "--full", "--no-dangling")
	}
	for _, path := range []string{source, dest} {
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			after, err := os.Stat(path)
			if err != nil || !os.SameFile(before, after) {
				t.Errorf("object removed or replaced: %s", path)
				return
			}
			checkFile(t, filepath.Dir(path), filepath.Base(path), string(data))
		}()
	}
	_, err := tree.FetchBaseline(t.Context(), rev.SHA, func(string, string) error {
		t.Fatal("fetch reached an unsafe object store")
		return nil
	})
	if err == nil {
		t.Fatal("accepted unsafe object store")
	}
}

// Force the rename after WalkDir has seen the lock and before its link
// count is read. A successful retry must have revisited earlier files.
func TestValidateStoreDuringIndexRename(t *testing.T) {
	tree := ManagedTree(t.TempDir(), 1, 42, 7, "github.com", "org/project")
	if err := tree.Provision(t.Context()); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(tree.Repository, "index.lock")
	write(t, tree.Repository, "index.lock", "temporary")
	visits := 0
	err := tree.validateStoreWith(t.Context(), func(path string) (bool, error) {
		if path == filepath.Join(tree.Repository, "HEAD") {
			visits++
		}
		if path == lock {
			if err := os.Rename(lock, filepath.Join(tree.Repository, "index.saved")); err != nil {
				return false, err
			}
		}
		return singleLink(path)
	})
	if err != nil || visits != 2 {
		t.Fatal(visits, err)
	}
	attempts := 0
	err = tree.validateStoreWith(t.Context(), func(string) (bool, error) { attempts++; return false, os.ErrNotExist })
	if err == nil || attempts != 4 {
		t.Fatal(attempts, err)
	}
}
