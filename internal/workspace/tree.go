// Package workspace manages isolated Git worktrees for coding and review.
package workspace

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Role selects the managed directory within an issue.
type Role string

const (
	// Coding starts detached and lets the coder choose the development branch.
	Coding Role = "coding"
	// Review always stays detached at a specific pull request revision.
	Review Role = "review"
)

// Tree identifies one worktree. Root and Repository must be absolute paths.
// The dispatcher serializes operations for the same task and stops writers
// before moving or removing their worktrees.
type Tree struct {
	Root       string
	Repository string
	ProjectID  int64
	Issue      int64
	Role       Role
	binding    *binding
}

// Revision identifies a full commit ID and an optional local branch name.
// An empty Branch requires a detached HEAD.
type Revision struct {
	SHA    string
	Branch string
}

// Prepare returns a clean tree at rev. The commit must already be available
// locally. A repair requires the original coding tree and its exact branch.
func (t Tree) Prepare(ctx context.Context, rev Revision) (string, error) {
	path, err := t.path(ctx, rev)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if rev.Branch != "" {
			return "", errors.New("original coding worktree missing; restore it before repair")
		}
		if err := t.add(ctx, path, rev.SHA); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	if err := t.verify(ctx, path, rev); err != nil {
		return "", err
	}
	return path, nil
}

// AdvanceReview moves a clean, previously verified review tree in place.
// A different detached commit could contain unsaved work and must be preserved.
func (t Tree) AdvanceReview(ctx context.Context, from, to string) error {
	if t.Role != Review || !validSHA(to) {
		return errors.New("expected a review tree and full target commit ID")
	}
	rev := Revision{SHA: from}
	path, err := t.path(ctx, rev)
	if err != nil {
		return err
	}
	if err := t.verify(ctx, path, rev); err != nil {
		return err
	}
	if err := checkCommit(ctx, path, to); err != nil {
		return err
	}
	if _, err := git(ctx, path, "checkout", "--detach", "--no-overwrite-ignore", to, "--"); err != nil {
		return err
	}
	return t.verify(ctx, path, Revision{SHA: to})
}

// CheckRemoval verifies that the tree at rev is safe to remove without deleting it.
func (t Tree) CheckRemoval(ctx context.Context, rev Revision) error {
	_, err := t.removalPath(ctx, rev)
	return err
}

func (t Tree) removalPath(ctx context.Context, rev Revision) (string, error) {
	path, err := t.path(ctx, rev)
	if err != nil {
		return "", err
	}
	if err := t.verifyWorktree(ctx, path, rev, true, ""); err != nil {
		return "", err
	}
	return path, nil
}

// Remove requires a clean worktree with no ignored files. Local branches are retained.
func (t Tree) Remove(ctx context.Context, rev Revision) error {
	path, err := t.removalPath(ctx, rev)
	if err != nil {
		return err
	}
	_, err = git(ctx, t.Repository, "worktree", "remove", "--", path)
	return err
}

func validSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

func (t Tree) path(ctx context.Context, rev Revision) (string, error) {
	if !validSHA(rev.SHA) || (t.Role == Review && rev.Branch != "") {
		return "", errors.New("expected a full commit ID and detached reviews")
	}
	path, err := t.location(ctx)
	if err != nil {
		return "", err
	}
	if t.binding != nil {
		return path, t.validateStore(ctx)
	}
	top, err := git(ctx, t.Repository, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	if !sameDir(top, t.Repository) {
		return "", errors.New("expected the root of the registered checkout")
	}
	return path, nil
}

func (t Tree) location(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !filepath.IsAbs(t.Root) || !filepath.IsAbs(t.Repository) || t.ProjectID <= 0 || t.Issue <= 0 || (t.Role != Coding && t.Role != Review) {
		return "", errors.New("expected absolute workspace and repository paths, positive IDs and a valid role")
	}
	root := filepath.Clean(t.Root)
	project := filepath.Join(root, strconv.FormatInt(t.ProjectID, 10))
	issue := filepath.Join(project, strconv.FormatInt(t.Issue, 10))
	path := filepath.Join(issue, string(t.Role))
	for _, dir := range []string{root, project, issue, path} {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("unsafe managed workspace path: %s", dir)
		}
	}
	if err := outsideCheckout(issue); err != nil {
		return "", err
	}
	if t.binding != nil {
		return path, t.checkBinding(root, project)
	}
	return path, nil
}

// Walk from the nearest existing ancestor so we catch checkout paths reached
// through aliases such as /var on macOS before creating any directories.
func outsideCheckout(parent string) error {
	for {
		resolved, err := filepath.EvalSymlinks(parent)
		if err == nil {
			parent = resolved
			break
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(parent) == parent {
			return err
		}
		parent = filepath.Dir(parent)
	}
	for ; ; parent = filepath.Dir(parent) {
		if _, err := os.Lstat(filepath.Join(parent, ".git")); !errors.Is(err, os.ErrNotExist) {
			return errors.New("managed worktrees must be outside Git checkouts")
		}
		if _, err := os.Lstat(filepath.Join(parent, "HEAD")); err == nil {
			if _, err := os.Lstat(filepath.Join(parent, "objects")); err == nil {
				return errors.New("workspace inside Git metadata")
			}
		}
		if filepath.Dir(parent) == parent {
			return nil
		}
	}
}

// CodingPath validates the intended detached workspace before reserving a writer.
func (t Tree) CodingPath(ctx context.Context, baseline string) (string, error) {
	if t.Role != Coding {
		return "", errors.New("expected a coding tree")
	}
	if t.binding != nil && validSHA(baseline) {
		return t.location(ctx)
	}
	return t.path(ctx, Revision{SHA: baseline})
}

// Inspect verifies ownership, cleanliness and the exact current revision without
// modifying a tree. Detached HEAD has an empty branch.
func (t Tree) Inspect(ctx context.Context, baseline string) (Revision, error) {
	if t.Role != Coding {
		return Revision{}, errors.New("expected a coding tree")
	}
	path, err := t.path(ctx, Revision{SHA: baseline})
	if err != nil {
		return Revision{}, err
	}
	if _, err := t.adminDir(ctx, path); err != nil {
		return Revision{}, err
	}
	head, err := git(ctx, path, "rev-parse", "HEAD", "--symbolic-full-name", "HEAD")
	if err != nil {
		return Revision{}, err
	}
	sha, ref, ok := strings.Cut(head, "\n")
	branch := strings.TrimPrefix(ref, "refs/heads/")
	if ref == "HEAD" {
		branch = ""
	}
	if !ok || !validSHA(sha) {
		return Revision{}, errors.New("cannot verify coding head")
	}
	rev := Revision{SHA: sha, Branch: branch}
	return rev, t.verify(ctx, path, rev)
}

// ReviewPath validates the intended detached review directory without creating it.
func (t Tree) ReviewPath(ctx context.Context, head string) (string, error) {
	if t.Role != Review {
		return "", errors.New("expected a review tree")
	}
	return t.path(ctx, Revision{SHA: head})
}

// Verify checks an existing tree without recreating a missing workspace.
func (t Tree) Verify(ctx context.Context, path string, rev Revision) error {
	expected, err := t.path(ctx, rev)
	if err != nil {
		return err
	}
	if path != expected {
		return errors.New("unexpected workspace location")
	}
	return t.verify(ctx, path, rev)
}

// Advances requires a new descendant of the previously verified commit.
// A rewind or force-pushed unrelated branch must not count as a repair.
func (t Tree) Advances(ctx context.Context, previous, next string) bool {
	if t.Role != Coding || !validSHA(previous) || !validSHA(next) || previous == next {
		return false
	}
	if _, err := t.path(ctx, Revision{SHA: previous}); err != nil {
		return false
	}
	_, err := git(ctx, t.Repository, "merge-base", "--is-ancestor", previous, next)
	return err == nil
}
