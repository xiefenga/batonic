package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func command(t *testing.T, dir string, args ...string) string {
	t.Helper()
	output, err := git(t.Context(), dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return output
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkFile(t *testing.T, dir, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || string(got) != want {
		t.Fatalf("%s: got %q, %v; want %q", name, got, err, want)
	}
}

func fixture(t *testing.T) (Tree, Revision) {
	t.Helper()
	base := t.TempDir()
	repo := filepath.Join(base, "developer checkout")
	command(t, base, "init", "-b", "main", repo)
	command(t, repo, "config", "user.name", "Test Owner")
	command(t, repo, "config", "user.email", "owner@example.org")
	command(t, repo, "config", "commit.gpgSign", "false")
	command(t, repo, "config", "core.autocrlf", "false")
	write(t, repo, ".gitignore", "ignored/\nodd-name.scratch\n")
	write(t, repo, "tracked", "original\n")
	command(t, repo, "add", ".")
	command(t, repo, "commit", "-m", "initial")
	return Tree{
		Root: filepath.Join(base, "managed workspaces"), Repository: repo,
		ProjectID: 1, Issue: 42, Role: Coding,
	}, Revision{SHA: command(t, repo, "rev-parse", "HEAD")}
}

func prepare(t *testing.T, tree Tree, rev Revision) string {
	t.Helper()
	path, err := tree.Prepare(t.Context(), rev)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestIndependentWorktrees(t *testing.T) {
	code, base := fixture(t)
	second, secondRev := fixture(t)
	second.ProjectID, second.Root = 2, code.Root
	review := code
	review.Role = Review

	// Inherited repository selectors must never redirect managed Git calls.
	t.Setenv("GIT_DIR", filepath.Join(code.Repository, ".git"))
	t.Setenv("GIT_WORK_TREE", code.Repository)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(code.Repository, ".git", "index"))
	write(t, code.Repository, "tracked", "staged\n")
	command(t, code.Repository, "add", "tracked")
	write(t, code.Repository, "tracked", "unstaged\n")
	write(t, code.Repository, "untracked", "local\n")

	codingPath := prepare(t, code, base)
	reviewPath := prepare(t, review, base)
	secondPath := prepare(t, second, secondRev)
	for path, suffix := range map[string]string{
		codingPath: "1/42/coding",
		reviewPath: "1/42/review",
		secondPath: "2/42/coding",
	} {
		if path != filepath.Join(code.Root, suffix) {
			t.Fatalf("unexpected path %s for %s", path, suffix)
		}
		checkFile(t, path, "tracked", "original\n")
	}
	command(t, codingPath, "checkout", "-b", "feature/task")
	write(t, codingPath, "tracked", "changed\n")
	command(t, codingPath, "commit", "-am", "change")
	head := command(t, codingPath, "rev-parse", "HEAD")
	repair := Revision{Branch: "feature/task", SHA: head}
	if prepare(t, code, repair) != codingPath {
		t.Fatal("repair moved the coding tree")
	}
	checkFile(t, reviewPath, "tracked", "original\n")
	if err := review.AdvanceReview(t.Context(), base.SHA, head); err != nil {
		t.Fatal(err)
	}
	current := Revision{SHA: head}
	if prepare(t, review, current) != reviewPath {
		t.Fatal("review path changed")
	}
	checkFile(t, reviewPath, "tracked", "changed\n")
	if err := review.AdvanceReview(t.Context(), base.SHA, base.SHA); err == nil {
		t.Fatal("stale review revision accepted")
	}
	if err := review.Remove(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	if prepare(t, review, current) != reviewPath {
		t.Fatal("review path changed after cleanup")
	}
	if err := code.Remove(t.Context(), repair); err != nil {
		t.Fatal(err)
	}
	if _, err := code.Prepare(t.Context(), repair); err == nil {
		t.Fatal("missing coding worktree silently replaced")
	}
	if got := command(t, code.Repository, "rev-parse", "feature/task"); got != head {
		t.Fatal("cleanup changed coding branch")
	}
	if got := command(t, code.Repository, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Fatal("developer branch changed")
	}
	if got := command(t, code.Repository, "show", ":tracked"); got != "staged" {
		t.Fatalf("developer index changed: %q", got)
	}
	checkFile(t, code.Repository, "tracked", "unstaged\n")
	checkFile(t, code.Repository, "untracked", "local\n")
	checkFile(t, secondPath, "tracked", "original\n")
}

func reject(t *testing.T, tree Tree, rev Revision) {
	t.Helper()
	if _, err := tree.Prepare(t.Context(), rev); err == nil {
		t.Error("unexpectedly accepted worktree")
	}
	if err := tree.Remove(t.Context(), rev); err == nil {
		t.Error("unexpectedly removed worktree")
	}
}

func TestPreserveWork(t *testing.T) {
	for _, name := range []string{"tracked", "untracked", "staged"} {
		t.Run(name, func(t *testing.T) {
			tree, rev := fixture(t)
			tree.Role = Review
			path := prepare(t, tree, rev)
			write(t, path, name, "local work")
			if name == "staged" {
				command(t, path, "add", name)
			}
			reject(t, tree, rev)
			if err := tree.AdvanceReview(t.Context(), rev.SHA, rev.SHA); err == nil {
				t.Fatal("dirty review tree accepted")
			}
			checkFile(t, path, name, "local work")
		})
	}
}

func TestIgnoredOutputsSurviveReuse(t *testing.T) {
	code, base := fixture(t)
	review := code
	review.Role = Review
	codingPath := prepare(t, code, base)
	reviewPath := prepare(t, review, base)
	nested := filepath.Join("ignored", "deps", "package", "output")
	for _, path := range []string{codingPath, reviewPath} {
		if err := os.MkdirAll(filepath.Join(path, filepath.Dir(nested)), 0o700); err != nil {
			t.Fatal(err)
		}
		write(t, path, nested, "build")
		write(t, path, "odd-name.scratch", "local")
	}

	command(t, codingPath, "checkout", "-b", "feature/task")
	write(t, codingPath, "tracked", "changed")
	command(t, codingPath, "commit", "-am", "change")
	head := Revision{SHA: command(t, codingPath, "rev-parse", "HEAD"), Branch: "feature/task"}
	if got, err := code.Inspect(t.Context(), base.SHA); err != nil || got != head {
		t.Fatalf("inspect = %v, %v; want %v", got, err, head)
	}
	prepare(t, code, head)
	if err := code.Verify(t.Context(), codingPath, head); err != nil {
		t.Fatal(err)
	}
	if err := review.AdvanceReview(t.Context(), base.SHA, head.SHA); err != nil {
		t.Fatal(err)
	}
	current := Revision{SHA: head.SHA}
	prepare(t, review, current)
	checkFile(t, reviewPath, "tracked", "changed")
	if err := code.Remove(t.Context(), head); err == nil {
		t.Fatal("removed coding tree with ignored files")
	}
	if err := review.Remove(t.Context(), current); err == nil {
		t.Fatal("removed review tree with ignored files")
	}
	for _, path := range []string{codingPath, reviewPath} {
		checkFile(t, path, nested, "build")
		checkFile(t, path, "odd-name.scratch", "local")
	}
}

func TestReviewPreservesIgnoredConflict(t *testing.T) {
	review, base := fixture(t)
	review.Role = Review
	path := prepare(t, review, base)
	write(t, path, "odd-name.scratch", "local")
	prepare(t, review, base)

	write(t, review.Repository, "odd-name.scratch", "incoming")
	command(t, review.Repository, "add", "-f", "odd-name.scratch")
	command(t, review.Repository, "commit", "-m", "track ignored path")
	next := command(t, review.Repository, "rev-parse", "HEAD")
	if err := review.AdvanceReview(t.Context(), base.SHA, next); err == nil {
		t.Fatal("advanced over ignored file")
	}
	checkFile(t, path, "odd-name.scratch", "local")
	if err := review.Verify(t.Context(), path, base); err != nil {
		t.Fatal(err)
	}
}

func TestRejectMismatches(t *testing.T) {
	tree, rev := fixture(t)
	path := prepare(t, tree, rev)
	wrong, _ := fixture(t)
	wrong.Root = tree.Root
	reject(t, wrong, rev)
	reject(t, tree, Revision{SHA: strings.Repeat("a", 40)})
	reject(t, tree, Revision{SHA: rev.SHA, Branch: "main"})
	command(t, path, "checkout", "-b", "unexpected")
	reject(t, tree, rev)
	if got := command(t, path, "symbolic-ref", "HEAD"); got != "refs/heads/unexpected" {
		t.Fatal("unexpected branch changed")
	}
}

func TestPreserveUnmanagedWorktree(t *testing.T) {
	tree, rev := fixture(t)
	path := filepath.Join(tree.Root, "1", "42", "coding")
	command(t, tree.Repository, "worktree", "add", "--detach", path, rev.SHA)
	reject(t, tree, rev)
	checkFile(t, path, "tracked", "original\n")
}

func TestCancellation(t *testing.T) {
	tree, rev := fixture(t)
	path := prepare(t, tree, rev)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := tree.Remove(ctx, rev); !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected result: %v", err)
	}
	checkFile(t, path, "tracked", "original\n")
}

func TestUnsafePaths(t *testing.T) {
	tree, rev := fixture(t)
	reject(t, tree, Revision{SHA: "--help"})
	bad := tree
	bad.Role = "../coding"
	reject(t, bad, rev)
	bad = tree
	bad.Root = filepath.Join(tree.Repository, "nested", "root")
	reject(t, bad, rev)
	if _, err := os.Stat(filepath.Join(tree.Repository, "nested")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created directory in developer checkout")
	}
	if err := os.Mkdir(tree.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tree.Repository, filepath.Join(tree.Root, "1")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	reject(t, tree, rev)
	if _, err := os.Stat(filepath.Join(tree.Repository, "42")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("followed project symlink")
	}
}

func TestPreserveHiddenChanges(t *testing.T) {
	tree, rev := fixture(t)
	path := prepare(t, tree, rev)
	command(t, path, "update-index", "--assume-unchanged", "tracked")
	write(t, path, "tracked", "hidden")
	reject(t, tree, rev)
	checkFile(t, path, "tracked", "hidden")
}

func TestPreserveLockedTree(t *testing.T) {
	tree, rev := fixture(t)
	path := prepare(t, tree, rev)
	command(t, tree.Repository, "worktree", "lock", path)
	reject(t, tree, rev)
	checkFile(t, path, "tracked", "original\n")
}

func TestInspectCoding(t *testing.T) {
	tree, base := fixture(t)
	path := prepare(t, tree, base)
	if rev, err := tree.Inspect(t.Context(), base.SHA); err != nil || rev != base {
		t.Fatal(rev, err)
	}
	command(t, path, "switch", "-c", "feature/1")
	write(t, path, "tracked", "change")
	if _, err := tree.Inspect(t.Context(), base.SHA); err == nil {
		t.Fatal("accepted dirty worktree")
	}
	command(t, path, "commit", "-am", "test")
	rev, err := tree.Inspect(t.Context(), base.SHA)
	if err != nil || rev.Branch != "feature/1" || !tree.Advances(t.Context(), base.SHA, rev.SHA) || tree.Advances(t.Context(), rev.SHA, base.SHA) || tree.Advances(t.Context(), base.SHA, base.SHA) {
		t.Fatal(rev, err)
	}
}
