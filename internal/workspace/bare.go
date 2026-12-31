package workspace

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// ManagedTree binds a GitHub task to its project's private object and ref store.
func ManagedTree(root string, project, issue, repositoryID int64, host, repository string) Tree {
	dir := filepath.Join(root, strconv.FormatInt(project, 10), "project.git")
	return Tree{Root: root, ProjectID: project, Issue: issue, Role: Coding, Repository: dir,
		binding: &binding{id: repositoryID, host: host, repo: repository}}
}

// ManagedGitLabTree binds a private store to a validated GitLab origin and namespace.
func ManagedGitLabTree(root string, project, issue, repositoryID int64, origin, repository string) Tree {
	t := ManagedTree(root, project, issue, repositoryID, origin, repository)
	t.binding.gitlab = true
	return t
}

type binding struct {
	gitlab     bool
	id         int64
	host, repo string
}

func (t Tree) checkBinding(root, project string) error {
	b := t.binding
	validName, _ := regexp.MatchString(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`, b.repo)
	validHost := b.host == "github.com"
	if b.gitlab {
		validHost, _ = regexp.MatchString(`^https?://[a-z0-9.\[\]:-]+$`, b.host)
		validName, _ = regexp.MatchString(`^([a-zA-Z0-9_][a-zA-Z0-9_.-]*/)+[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`, b.repo)
	}
	if t.Repository != filepath.Join(project, "project.git") || b.id <= 0 || !validHost ||
		!validName || strings.HasSuffix(b.repo, "/.") || strings.HasSuffix(b.repo, "/..") {
		return errors.New("invalid managed repository binding")
	}
	for ancestor := filepath.Dir(root); filepath.Dir(ancestor) != ancestor; ancestor = filepath.Dir(ancestor) {
		// macOS uses system aliases for its temporary directories.
		if runtime.GOOS == "darwin" && (ancestor == "/var" || ancestor == "/tmp") {
			continue
		}
		info, err := os.Lstat(ancestor)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("symlink in workspace root")
		}
	}
	return nil
}

func (t Tree) marker() ([]byte, error) {
	config, err := os.ReadFile(filepath.Join(t.Repository, "config"))
	if err != nil {
		return nil, err
	}
	return fmt.Appendf(nil, "batonic-v1\n%d\n%d\n%s\n%s\n%q\n%x\n", t.ProjectID, t.binding.id, t.binding.host, t.binding.repo, t.Repository, sha256.Sum256(config)), nil
}

// Provision creates only an absent repository. An interrupted initialization
// leaves evidence for inspection and is never resumed by running init again.
func (t Tree) Provision(ctx context.Context) error {
	if t.binding == nil || t.Role != Coding {
		return errors.New("expected managed coding tree")
	}
	if _, err := t.location(ctx); err != nil {
		return err
	}
	parent := filepath.Dir(t.Repository)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	lock := t.Repository + ".init"
	for attempt := 0; ; attempt++ {
		err := os.Mkdir(lock, 0700)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) || attempt >= 100 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	defer func() { _ = os.Remove(lock) }()
	if err := os.Mkdir(t.Repository, 0700); err == nil {
		if _, err := git(ctx, t.Repository, "init", "--bare", "--template=", "-b", "batonic-unborn"); err != nil {
			return err
		}
		data, err := t.marker()
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(t.Repository, "batonic"), data, 0600); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	return t.validateStore(ctx)
}

func (t Tree) validateStore(ctx context.Context) error {
	return t.validateStoreWith(ctx, singleLink)
}

// Git can rename a temporary file between directory enumeration and
// inspection. Restart at the root on disappearance only. Never accept an
// unchecked entry or retry a failed ownership, link or integrity check.
func (t Tree) validateStoreWith(ctx context.Context, check func(string) (bool, error)) error {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := t.validateStoreOnce(ctx, check)
		if !errors.Is(err, fs.ErrNotExist) || attempt >= 3 {
			return err
		}
	}
}

func (t Tree) validateStoreOnce(ctx context.Context, check func(string) (bool, error)) error {
	dir := t.Repository
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return errors.New("expected private bare repository")
	}
	// Check redirects before invoking Git, including loose refs and pack paths.
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// A writable root must not contain another checkout's files,
		// even when their contents pass Git's integrity checks.
		if !d.IsDir() {
			if !d.Type().IsRegular() {
				return errors.New("unsafe file in managed repository")
			}
			ok, err := check(path)
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("unsafe file in managed repository")
			}
		}
		parent := filepath.Dir(path)
		if strings.EqualFold(d.Name(), "commondir") && filepath.Dir(parent) == filepath.Join(dir, "worktrees") {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if strings.TrimRight(string(data), "\r\n") != "../.." {
				return errors.New("unexpected Git common directory")
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return err
	}
	for _, name := range []string{".git", "gitdir", "commondir", "refs/replace", "config.worktree", "objects/info/alternates", "objects/info/http-alternates", "info/grafts", "shallow"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
			return errors.New("unexpected repository layout")
		}
	}
	expected, err := t.marker()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(dir, "batonic"))
	if err != nil || string(data) != string(expected) {
		return errors.New("cannot verify managed repository ownership or configuration")
	}
	meta, err := git(ctx, dir, "rev-parse", "--is-bare-repository", "--absolute-git-dir")
	bare, path, _ := strings.Cut(meta, "\n")
	if err != nil {
		return err
	}
	if bare != "true" || !sameDir(path, dir) {
		return errors.New("invalid managed bare repository")
	}
	_, err = git(ctx, dir, "fsck", "--full", "--no-dangling")
	return err
}

// FetchBaseline pins the fetched target in a task-specific ref. Checking for
// object existence alone could accept a stale commit from an earlier fetch.
func (t Tree) FetchBaseline(ctx context.Context, sha string, fetch func(dir, ref string) error) (string, error) {
	return t.FetchCodingBaseline(ctx, sha, fetch, nil)
}

// FetchCodingBaseline accepts an advanced fetch only with both local ancestry
// and independent provider confirmation of the exact fetched commit.
func (t Tree) FetchCodingBaseline(ctx context.Context, sha string, fetch func(dir, ref string) error, verified func(string) error) (string, error) {
	path, err := t.CodingPath(ctx, sha)
	if err != nil {
		return "", err
	}
	if err := t.Provision(ctx); err != nil {
		return "", err
	}
	if _, err := os.Lstat(path); err == nil {
		if err := t.verify(ctx, path, Revision{SHA: sha}); err != nil {
			return "", err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	got, err := t.fetchTarget(ctx, fetch)
	if err != nil {
		return "", err
	}
	if got != sha {
		if verified == nil {
			return "", errors.New("fetched target differs from observed baseline")
		}
		if err := verified(got); err != nil {
			return "", err
		}
		if !t.Advances(ctx, sha, got) {
			return "", errors.New("cannot verify local baseline ancestry")
		}
	}
	return t.Prepare(ctx, Revision{SHA: sha})
}

// CoderDirectories returns the verified writable roots for an opt-in launcher.
func (t Tree) CoderDirectories(ctx context.Context, path string, rev Revision) (string, string, error) {
	if t.binding == nil || t.Role != Coding {
		return "", "", errors.New("cannot verify managed coding workspace")
	}
	if err := t.Verify(ctx, path, rev); err != nil {
		return "", "", err
	}
	admin, err := t.adminDir(ctx, path)
	return t.Repository, admin, err
}

// CodingAbsent also checks Git's registrations. A removed directory can
// still have a linked worktree with its own HEAD and index.
func (t Tree) CodingAbsent(ctx context.Context, sha string) bool {
	path, err := t.path(ctx, Revision{SHA: sha})
	if err != nil || t.binding == nil || t.Role != Coding {
		return false
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	// Git records canonical paths, including macOS /private/var aliases.
	project, err := filepath.EvalSymlinks(filepath.Dir(t.Repository))
	if err != nil {
		return false
	}
	canonical := filepath.Join(project, strconv.FormatInt(t.Issue, 10), string(t.Role))
	list, err := git(ctx, t.Repository, "worktree", "list", "--porcelain", "-z")
	if err != nil || !strings.HasPrefix(list, "worktree ") {
		return false
	}
	for field := range strings.SplitSeq(list, "\x00") {
		if dir, ok := strings.CutPrefix(field, "worktree "); ok && (strings.EqualFold(filepath.Clean(dir), path) || strings.EqualFold(filepath.Clean(dir), canonical)) {
			return false
		}
	}
	return true
}

// ErrSyncTargetChanged indicates a successful fetch of a different target.
var ErrSyncTargetChanged = errors.New("sync target changed")

// FetchSync downloads a pinned target without checking it out or moving
// the feature branch. Reject a racing fetch or workspace edit.
func (t Tree) FetchSync(ctx context.Context, path string, rev Revision, baseline, target string, fetch func(string, string) error) error {
	if t.Role != Coding || rev.Branch == "" || t.Verify(ctx, path, rev) != nil {
		return errors.New("invalid sync workspace")
	}
	got, err := t.fetchTarget(ctx, fetch)
	if err != nil {
		return err
	}
	if got != target {
		return ErrSyncTargetChanged
	}
	if !t.Advances(ctx, baseline, got) {
		return errors.New("cannot verify sync target")
	}
	return t.Verify(ctx, path, rev)
}

func (t Tree) fetchTarget(ctx context.Context, fetch func(string, string) error) (string, error) {
	ref := "refs/batonic/baselines/" + strconv.FormatInt(t.Issue, 10)
	// A symbolic destination could redirect the fetch to a coding branch.
	if data, err := os.ReadFile(filepath.Join(t.Repository, ref)); err == nil {
		if !validSHA(strings.TrimRight(string(data), "\r\n")) {
			return "", errors.New("invalid baseline ref")
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := fetch(t.Repository, ref); err != nil {
		return "", err
	}
	return git(ctx, t.Repository, "rev-parse", "--verify", ref)
}
