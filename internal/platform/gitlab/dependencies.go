package gitlab

import (
	"context"
	"fmt"

	"github.com/xiefenga/batonic/internal/platform"
)

type linkedIssue struct {
	BlockedBy int `json:"blocking_issues_count"`
	ID, IID   int64
	Project   int64  `json:"project_id"`
	Relation  string `json:"link_type"`
}

// Blockers normalizes links from the requested issue's perspective.
func (r *Reader) Blockers(ctx context.Context, _ string, number int64) ([]platform.Dependency, error) {
	links, err := pages[linkedIssue](ctx, r, fmt.Sprintf("issues/%d/links", number))
	if err != nil {
		return nil, err
	}
	var out []platform.Dependency
	for _, link := range links {
		switch link.Relation {
		case "relates_to", "blocks":
			continue
		case "is_blocked_by":
			if link.Project <= 0 || link.ID <= 0 || link.IID <= 0 {
				return nil, ErrPullRequestUncertain
			}
			out = append(out, platform.Dependency{Number: link.IID, ID: link.ID, BlockedBy: link.BlockedBy, External: link.Project != r.binding.ProjectID})
		default:
			return nil, ErrPullRequestUncertain
		}
	}
	return out, nil
}

// ClosingChanges verifies the project and issue before reading closing MRs.
func (r *Reader) ClosingChanges(ctx context.Context, _ string, ref platform.Dependency) ([]platform.ClosingChange, error) {
	if ref.External {
		return nil, ErrPullRequestUncertain
	}
	i, err := r.issue(ctx, ref.Number)
	if err != nil {
		return nil, err
	}
	if i.ID != ref.ID || i.BlockedBy > ref.VisibleBlockers {
		return nil, ErrPullRequestUncertain
	}
	rows, err := pages[mergeRequest](ctx, r, fmt.Sprintf("issues/%d/closed_by", ref.Number))
	if err != nil {
		return nil, err
	}
	var out []platform.ClosingChange
	for _, m := range rows {
		if m.Project != r.binding.ProjectID || m.Target != r.binding.ProjectID || m.ID <= 0 || m.IID <= 0 || m.Base == "" || (m.State != "opened" && m.State != "closed" && m.State != "merged" && m.State != "locked") {
			return nil, ErrPullRequestUncertain
		}
		out = append(out, platform.ClosingChange{Number: m.IID, Target: m.Base, Merged: m.State == "merged"})
	}
	return out, nil
}
