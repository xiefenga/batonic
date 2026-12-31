package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"

	"github.com/xiefenga/batonic/internal/platform"
)

// PullRequest identifies a verified GitLab MR revision.
type PullRequest = platform.PullRequest

// ErrPullRequestUncertain requires reconciliation before another write.
var ErrPullRequestUncertain = errors.New("verify GitLab closing links, project, Coder, branches and revision before retrying")

type mergeRequest struct {
	ID, IID        int64
	Project        int64  `json:"project_id"`
	Source         int64  `json:"source_project_id"`
	Target         int64  `json:"target_project_id"`
	Branch         string `json:"source_branch"`
	Base           string `json:"target_branch"`
	Author         account
	MergeUser      account `json:"merge_user"`
	SHA, State     string
	HasConflicts   *bool  `json:"has_conflicts"`
	DetailedStatus string `json:"detailed_merge_status"`
}

func (m mergeRequest) conflict() bool {
	return m.HasConflicts != nil && *m.HasConflicts || m.DetailedStatus == "conflict"
}

func (r *Reader) matches(m mergeRequest, p PullRequest) bool {
	project := r.binding.ProjectID
	return m.ID > 0 && m.IID == p.Number && m.Project == project && m.Source == project && m.Target == project &&
		m.Author.ID == r.binding.Bot.ID && m.Base == p.Target && m.Branch == p.Branch && m.SHA == p.HeadSHA
}

func validRevision(target, branch, sha string) bool {
	return target != "" && branch != "" && branch != target && branch != "." && branch != ".." && validCommit(sha)
}

func validCommit(sha string) bool {
	return regexp.MustCompile("^[0-9a-f]{40}$").MatchString(sha)
}

// DiscoverPullRequest accepts only reciprocal closing links, even for
// non-default targets. Empty branch and SHA request preflight. Only (nil,
// nil) indicates that no candidate was found.
func (r *Reader) DiscoverPullRequest(ctx context.Context, issue int64, target, branch, sha string) (*PullRequest, error) {
	return r.discover(ctx, issue, target, branch, sha, false)
}

// RecoverPullRequest permits a merged MR with reciprocal links and a deleted branch.
func (r *Reader) RecoverPullRequest(ctx context.Context, issue int64, target, branch, sha string) (*PullRequest, error) {
	return r.discover(ctx, issue, target, branch, sha, true)
}

func (r *Reader) discover(ctx context.Context, issue int64, target, branch, sha string, recovery bool) (*PullRequest, error) {
	if issue <= 0 || target == "" || (branch != "" || sha != "") && !validRevision(target, branch, sha) {
		return nil, ErrPullRequestUncertain
	}
	path := fmt.Sprintf("issues/%d/", issue)
	closing, err := pages[mergeRequest](ctx, r, path+"closed_by")
	if err != nil {
		return nil, err
	}
	related, err := pages[mergeRequest](ctx, r, path+"related_merge_requests")
	if err != nil {
		return nil, err
	}
	if branch != "" {
		existing, err := pages[mergeRequest](ctx, r, "merge_requests?scope=all&state=opened&source_branch="+url.QueryEscape(branch))
		if err != nil {
			return nil, err
		}
		related = append(related, existing...)
	}
	if len(closing) == 0 && len(related) == 0 {
		return nil, nil
	}
	if len(closing) != 1 {
		return nil, ErrPullRequestUncertain
	}
	candidate := closing[0]
	p := PullRequest{Number: candidate.IID, Branch: branch, Target: target, HeadSHA: sha}
	merged := recovery && candidate.State == "merged"
	if p.Number <= 0 || branch == "" || !r.matches(candidate, p) || !merged && candidate.State != "opened" {
		return nil, ErrPullRequestUncertain
	}
	for _, m := range related {
		if m.ID != candidate.ID || !r.matches(m, p) || m.State != candidate.State {
			return nil, ErrPullRequestUncertain
		}
	}
	links, err := pages[issueRow](ctx, r, fmt.Sprintf("merge_requests/%d/closes_issues", p.Number))
	if err != nil {
		return nil, err
	}
	row, err := r.issue(ctx, issue)
	if err != nil {
		return nil, err
	}
	// Preserve trigger loss even when later linkage checks fail. A fully
	// verified merge still settles the task after automatic issue closure.
	err = r.verifyLink(ctx, p, candidate, row, links)
	if revoked := r.revocation(row); revoked != nil && (!merged || err != nil) {
		return nil, errors.Join(err, revoked)
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (r *Reader) verifyLink(ctx context.Context, p PullRequest, candidate mergeRequest, row issueRow, links []issueRow) error {
	merged := candidate.State == "merged"
	found := false
	for _, link := range links {
		if link.ID <= 0 || link.IID <= 0 || link.ProjectID <= 0 {
			return ErrPullRequestUncertain
		}
		if link.ID == row.ID || link.ProjectID == row.ProjectID && link.IID == row.IID {
			if found || link.ID != row.ID || link.ProjectID != row.ProjectID || link.IID != row.IID {
				return ErrPullRequestUncertain
			}
			found = true
		}
	}
	if !found || row.State != "opened" && (!merged || row.State != "closed") {
		return ErrPullRequestUncertain
	}
	if !merged {
		var head struct {
			Name   string
			Commit struct{ ID string }
		}
		if _, err := r.get(ctx, "repository/branches/"+url.PathEscape(p.Branch), &head); err != nil {
			return err
		}
		if head.Name != p.Branch || head.Commit.ID != p.HeadSHA {
			return ErrPullRequestUncertain
		}
	}
	m, err := r.pull(ctx, p)
	if err != nil {
		return err
	}
	if m.ID != candidate.ID || m.State != candidate.State {
		return ErrPullRequestUncertain
	}
	return nil
}

func (r *Reader) pull(ctx context.Context, p PullRequest) (mergeRequest, error) {
	var m mergeRequest
	if p.Number <= 0 || !validRevision(p.Target, p.Branch, p.HeadSHA) {
		return m, ErrPullRequestUncertain
	}
	if _, err := r.get(ctx, fmt.Sprintf("merge_requests/%d", p.Number), &m); err != nil {
		return mergeRequest{}, err
	}
	if !r.matches(m, p) {
		// Preserve a changed head only when every other MR binding matches.
		p.HeadSHA = m.SHA
		if validCommit(m.SHA) && r.matches(m, p) {
			return m, ErrPullRequestUncertain
		}
		return mergeRequest{}, ErrPullRequestUncertain
	}
	return m, nil
}

// States reads a previously verified MR and its issue independently. A
// merged MR may leave the issue open and its source branch may be gone.
func (r *Reader) States(ctx context.Context, p PullRequest, issue int64) (mergeState, issueState string, err error) {
	m, err := r.pull(ctx, p)
	if err != nil {
		return "", "", err
	}
	if m.State != "opened" && m.State != "closed" && m.State != "merged" {
		return "", "", ErrPullRequestUncertain
	}
	row, err := r.issue(ctx, issue)
	if err != nil {
		return "", "", err
	}
	return m.State, row.State, nil
}

// CheckFetchWork checks issue relations across all MR states, including
// merges during backoff on a non-default target.
func (r *Reader) CheckFetchWork(ctx context.Context, repo string, issue int64, target, _, _ string) error {
	if repo != r.binding.Repository {
		return ErrPullRequestUncertain
	}
	mr, err := r.DiscoverPullRequest(ctx, issue, target, "", "")
	if mr != nil {
		return ErrPullRequestUncertain
	}
	return err
}
