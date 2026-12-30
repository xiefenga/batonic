package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/xiefenga/batonic/internal/platform"
)

// DefaultBranch rechecks registered project metadata at the chosen origin.
func (r *Reader) DefaultBranch(ctx context.Context, _ string) (string, error) {
	b := r.binding
	var p projectInfo
	if _, err := r.request(ctx, "GET", fmt.Sprintf("%s/api/v4/projects/%d", b.Host, b.ProjectID), r.token, &p); err != nil {
		return "", err
	}
	if p.ID != b.ProjectID || p.Path != b.Repository || !b.matchesCloneURL(p.URL) || p.Archived || p.Branch == "" || p.MR == "disabled" {
		return "", ErrPullRequestUncertain
	}
	return p.Branch, nil
}

// BranchSHA verifies the branch name and full commit ID.
func (r *Reader) BranchSHA(ctx context.Context, _, name string) (string, error) {
	var v struct {
		Name   string
		Commit struct{ ID string }
	}
	if _, err := r.get(ctx, "repository/branches/"+url.PathEscape(name), &v); err != nil {
		if errors.Is(err, readStatus(http.StatusNotFound)) {
			return "", platform.ErrBranchMissing
		}
		return "", err
	}
	if v.Name != name || !validCommit(v.Commit.ID) {
		return "", ErrPullRequestUncertain
	}
	return v.Commit.ID, nil
}

// VerifyAdvance requires the previous tip to be the merge base of both exact commits.
func (r *Reader) VerifyAdvance(ctx context.Context, previous, tip string) error {
	if !validCommit(previous) || !validCommit(tip) {
		return ErrPullRequestUncertain
	}
	if previous == tip {
		return nil
	}
	var base struct{ ID string }
	refs := url.Values{"refs[]": {previous, tip}}
	if _, err := r.get(ctx, "repository/merge_base?"+refs.Encode(), &base); err != nil {
		return err
	}
	if !validCommit(base.ID) {
		return ErrPullRequestUncertain
	}
	if base.ID != previous {
		return platform.ErrTargetChanged
	}
	return nil
}

// Revision checks a tracked MR, including reciprocal links while open.
// A deleted source branch after merge must not prevent terminal observation.
func (r *Reader) Revision(ctx context.Context, p PullRequest, issue, reviewer int64) (platform.Revision, int64, error) {
	var v platform.Revision
	m, err := r.pull(ctx, p)
	if err != nil {
		return v, 0, err
	}
	row, err := r.issue(ctx, issue)
	if err != nil {
		return v, 0, err
	}
	v.IssueTitle = row.Title
	v.HeadSHA, v.IssueState = m.SHA, row.State
	if row.State == "opened" {
		v.IssueState = "open"
	}
	switch m.State {
	case "merged":
		v.Merged = true
		actor := m.MergeUser
		if actor.ID > 0 && actor.Username != "" && actor.ID != reviewer && actor.ID != r.binding.Bot.ID && (actor.Bot == nil || !*actor.Bot) {
			var humans []account
			endpoint := r.binding.Host + "/api/v4/users?humans=true&username=" + url.QueryEscape(actor.Username)
			if _, err := r.request(ctx, "GET", endpoint, r.token, &humans); err == nil && len(humans) == 1 && humans[0].ID == actor.ID && humans[0].Username == actor.Username && (humans[0].Bot == nil || !*humans[0].Bot) {
				v.MergedByType = "User"
			}
		}
	case "closed":
		v.Closed = true
	case "opened":
		v.Conflict = m.HasConflicts || m.DetailedStatus == "conflict"
		found, err := r.DiscoverPullRequest(ctx, issue, p.Target, p.Branch, p.HeadSHA)
		// Discovery rechecks the issue for reciprocal links. Neither read
		// can restore authority lost on the other.
		if errors.Is(err, platform.ErrIssueClosed) {
			v.IssueState = "closed"
		}
		if revoked := r.revocation(row); revoked != nil {
			err = errors.Join(err, revoked)
		}
		if err != nil {
			return v, 0, err
		}
		if found == nil || *found != p {
			return v, 0, ErrPullRequestUncertain
		}
		v.BaseSHA, err = r.BranchSHA(ctx, "", p.Target)
		if err != nil {
			return v, 0, err
		}
	default:
		return v, 0, ErrPullRequestUncertain
	}
	return v, m.ID, nil
}

// ReadReview rechecks a completed review without acquiring a Reviewer token.
// Only a verified write receipt for this MR and head can supply approval proof.
func (r *Reader) ReadReview(ctx context.Context, p PullRequest, mrID, reviewer int64, round ReviewRound, approved bool) (ReviewEvidence, error) {
	s := ReviewSession{reader: r, pull: p, mrID: mrID, reviewer: reviewer, requests: true, round: round}
	if approved {
		s.proof = ApprovalProof{reviewer, s.round}
	}
	return s.Observe(ctx)
}

// VerifyAdvance requires the previous target to be the merge base of both tips.
func (r *Reader) VerifyAdvance(ctx context.Context, repo, from, to string) error {
	if repo != r.binding.Repository || !validCommit(from) || !validCommit(to) || from == to {
		return ErrPullRequestUncertain
	}
	var base struct{ ID string }
	refs := url.Values{"refs[]": {from, to}}
	if _, err := r.get(ctx, "repository/merge_base?"+refs.Encode(), &base); err != nil {
		return err
	}
	if base.ID != from {
		return ErrPullRequestUncertain
	}
	return nil
}

// VerifyCoder checks the registered project bot and branch protections again.
func (r *Reader) VerifyCoder(ctx context.Context) error {
	if r.binding.Role != "Coder" {
		return ErrPullRequestUncertain
	}
	// Registration provides operator guidance, but recovery also needs the
	// original read category, including failures to read branch protection.
	var readErr error
	current, warnings, err := r.binding.verifyBinding("Coder", r.token, func(path string, out any) bool {
		_, readErr = r.request(ctx, "GET", r.binding.Host+"/api/v4/"+path, r.token, out)
		return readErr == nil
	})
	if readErr != nil {
		return readErr
	}
	if err != nil {
		return err
	}
	if current != r.binding || len(warnings) > 0 {
		return ErrPullRequestUncertain
	}
	return nil
}
