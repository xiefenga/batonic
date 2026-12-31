package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Only local objects are used. Inherited Git settings must not redirect Git
// to a developer's worktree or index. Never relay raw Git diagnostics.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = dir
	cmd.Stderr = io.Discard
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("git %s failed: %w", args[0], err)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// ExternalFile checks that neither a selected path nor its resolved target
// belongs to the checkout. Reject hard links and compare directory identities
// so case-insensitive aliases cannot bypass the check.
func ExternalFile(checkout, path, resolved string) bool {
	root, err := os.Stat(checkout)
	if err != nil || !root.IsDir() {
		return false
	}
	if ok, err := singleLink(resolved); err != nil || !ok {
		return false
	}
	for _, name := range []string{path, resolved} {
		for dir := filepath.Dir(name); ; dir = filepath.Dir(dir) {
			parent, err := os.Stat(dir)
			if err != nil || os.SameFile(parent, root) {
				return false
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return true
}

// CheckRemoteProxies rejects TLS overrides and remote-specific routing before a role can use
// the repository. Git gives remote.<name>.proxy precedence over http.proxy.
// Read only names, including worktree config and conditional includes.
func CheckRemoteProxies(ctx context.Context, dir string) error {
	if !filepath.IsAbs(dir) {
		return errors.New("specify an absolute Git worktree path")
	}
	if _, err := git(ctx, dir, "rev-parse", "--show-toplevel"); err != nil {
		return errors.New("cannot verify Git worktree")
	}
	names, err := git(ctx, dir, "config", "--includes", "--null", "--name-only", "--list")
	if err != nil {
		return errors.New("cannot verify Git remote proxy settings")
	}
	for key := range strings.SplitSeq(names, "\x00") {
		// Repository URL rewrites run before the private GitLab remote helper
		// and could disguise the original repository or explicit port.
		if strings.HasPrefix(key, "url.") && (strings.HasSuffix(key, ".insteadof") || strings.HasSuffix(key, ".pushinsteadof")) {
			return errors.New("remove repository URL rewrites before using GitLab")
		}
		if strings.HasPrefix(key, "http.") {
			switch key[strings.LastIndexByte(key, '.')+1:] {
			case "sslcainfo", "sslcapath", "sslverify", "sslbackend", "schannelusesslcainfo", "schannelcheckrevoke":
				return errors.New("remove repository HTTP TLS overrides before using GitLab")
			}
		}
		if strings.HasPrefix(key, "remote.") && strings.HasSuffix(key, ".proxy") {
			return errors.New("remove remote.<name>.proxy settings from the Git worktree before using GitLab")
		}
	}
	return nil
}

func checkCommit(ctx context.Context, dir, sha string) error {
	commit, err := git(ctx, dir, "rev-parse", "--verify", sha+"^{commit}")
	if err != nil {
		return err
	}
	if commit != sha {
		return errors.New("expected a commit ID, not a tag or abbreviated revision")
	}
	return nil
}

// A path alone cannot distinguish a Batonic worktree from one created by
// the user. Store ownership in Git's per-worktree administration directory,
// outside tracked files, so replacing a worktree invalidates the marker.
func (t Tree) add(ctx context.Context, path, sha string) error {
	if err := checkCommit(ctx, t.Repository, sha); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if _, err := git(ctx, t.Repository, "worktree", "add", "--detach", "--", path, sha); err != nil {
		return err
	}
	admin, err := t.adminDir(ctx, path)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(admin, "batonic"), []byte(path), 0o600)
}

func (t Tree) adminDir(ctx context.Context, path string) (string, error) {
	if t.binding != nil {
		file := filepath.Join(path, ".git")
		info, err := os.Lstat(file)
		if err != nil || !info.Mode().IsRegular() {
			return "", errors.New("expected linked worktree file")
		}
		data, err := os.ReadFile(file)
		target, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
		if err != nil || !ok || !filepath.IsAbs(target) || filepath.FromSlash(target) != filepath.Clean(target) ||
			!sameDir(filepath.Dir(target), filepath.Join(t.Repository, "worktrees")) {
			return "", errors.New("unexpected worktree administration directory")
		}
	}
	common, err := git(ctx, t.Repository, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	meta, err := git(ctx, path, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir", "--git-dir")
	if err != nil {
		return "", err
	}
	fields := strings.Split(meta, "\n")
	if len(fields) != 3 || !sameDir(fields[0], path) || !sameDir(fields[1], common) || !sameDir(filepath.Dir(fields[2]), filepath.Join(common, "worktrees")) {
		return "", errors.New("worktree does not belong to the registered repository")
	}
	// Check the reverse registration too. A copied .git file can point to a
	// valid admin directory that Git associates with a different checkout.
	link, err := os.ReadFile(filepath.Join(fields[2], "gitdir"))
	if err != nil {
		return "", err
	}
	target := strings.TrimRight(string(link), "\r\n")
	if !filepath.IsAbs(target) {
		target = filepath.Join(fields[2], target)
	}
	if !sameDir(filepath.Dir(target), path) || filepath.Base(target) != ".git" {
		return "", errors.New("worktree registration points elsewhere")
	}
	return fields[2], nil
}

func sameDir(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

func (t Tree) verify(ctx context.Context, path string, rev Revision) error {
	return t.verifyWorktree(ctx, path, rev, false, "")
}

func (t Tree) verifyWorktree(ctx context.Context, path string, rev Revision, forRemoval bool, resumeTarget string) error {
	admin, err := t.adminDir(ctx, path)
	if err != nil {
		return err
	}
	owner, err := os.ReadFile(filepath.Join(admin, "batonic"))
	if err != nil || string(owner) != path {
		return errors.New("cannot verify managed worktree ownership")
	}
	for _, name := range []string{"locked", "index.lock", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-apply", "rebase-merge", "sequencer", "BISECT_START"} {
		if info, err := os.Lstat(filepath.Join(admin, name)); !errors.Is(err, os.ErrNotExist) {
			if name == "MERGE_HEAD" && resumeTarget != "" && err == nil && info.Mode().IsRegular() {
				data, e := os.ReadFile(filepath.Join(admin, name))
				if e == nil && string(data) == resumeTarget+"\n" {
					continue
				}
			}
			return errors.New("worktree locked or Git operation in progress")
		}
	}
	head, err := git(ctx, path, "rev-parse", "HEAD", "--symbolic-full-name", "HEAD")
	if err != nil {
		return err
	}
	ref := "HEAD"
	if rev.Branch != "" {
		ref = "refs/heads/" + rev.Branch
	}
	if head != rev.SHA+"\n"+ref {
		return errors.New("worktree branch or commit differs from expected revision")
	}
	// Both status and worktree remove can miss changes hidden by the
	// assume-unchanged or skip-worktree index flags. Require ordinary entries.
	files, err := git(ctx, path, "ls-files", "-v", "-z")
	if err != nil {
		return err
	}
	for file := range strings.SplitSeq(files, "\x00") {
		if file != "" && !strings.HasPrefix(file, "H ") {
			return errors.New("worktree has hidden or unmerged index entries")
		}
	}
	args := []string{"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none"}
	// Git worktree remove can discard ignored files. Only enumerate them
	// before removal so ordinary verification can skip ignored directories.
	if forRemoval {
		args = append(args, "--ignored")
	}
	status, err := git(ctx, path, args...)
	if err != nil {
		return err
	}
	if status != "" && resumeTarget == "" {
		return errors.New("worktree has local changes; inspect before continuing")
	}
	return nil
}

// ResumeDirectories accepts inspected edits only on the original managed
// branch. Unresolved entries and operations other than a pinned merge fail.
func (t Tree) ResumeDirectories(ctx context.Context, path string, rev Revision, target string) (string, string, error) {
	expected, err := t.path(ctx, rev)
	if err != nil || t.Role != Coding || t.binding == nil || expected != path || rev.Branch == "" || !validSHA(target) {
		return "", "", errors.New("cannot verify repair workspace")
	}
	if err = t.verifyWorktree(ctx, path, rev, false, target); err != nil {
		return "", "", err
	}
	admin, err := t.adminDir(ctx, path)
	return t.Repository, admin, err
}

// ResolvedMerge checks that the index has no unresolved stages and the merge
// names exactly the expected target. ResumeDirectories also verifies ownership.
func (t Tree) ResolvedMerge(ctx context.Context, path, target string) bool {
	admin, err := t.adminDir(ctx, path)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(filepath.Join(admin, "MERGE_HEAD"))
	if err != nil || string(data) != target+"\n" {
		return false
	}
	unresolved, err := git(ctx, path, "ls-files", "-u", "-z")
	return err == nil && unresolved == ""
}
