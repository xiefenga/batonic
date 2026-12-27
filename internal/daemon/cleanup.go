package daemon

import (
	"context"

	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workspace"
)

// cleanup runs only after the merge has been persisted. Never use paths from
// task records as deletion targets, or recreate a missing tree during cleanup.
func (d dispatcher) cleanup(ctx context.Context, t store.Task, r github.Revision) string {
	if d.cfg.Workspace.Cleanup != "on_merge" {
		return "worktrees retained (cleanup disabled)"
	}
	if t.Phase != "Done" || t.Paused || t.Cancelled || t.Pending || ctx.Err() != nil ||
		t.ProjectID != d.p.ID || t.CoderID != d.p.Coder.BotID || t.PullRequest <= 0 ||
		!r.Merged || r.Closed || t.HeadSHA == "" || r.HeadSHA != t.HeadSHA || t.Branch == "" {
		return "worktrees retained (merge or task could not be verified)"
	}

	coding := d.tree(t.Issue)
	path, err := coding.CodingPath(ctx, t.HeadSHA)
	if err != nil || path != t.Workspace {
		return "worktrees retained (coding path could not be verified)"
	}
	expected := workspace.Revision{SHA: t.HeadSHA, Branch: t.Branch}
	if t.ReviewSHA != "" {
		review := coding
		review.Role = workspace.Review
		reviewPath, err := review.ReviewPath(ctx, t.ReviewSHA)
		if err != nil || t.RunWorkspace != path && t.RunWorkspace != reviewPath {
			return "worktrees retained (review path could not be verified)"
		}
		// Check both trees before removing either. Remove repeats the coding
		// checks in case local work changed during review cleanup.
		if actual, err := coding.Inspect(ctx, t.HeadSHA); err != nil || actual != expected {
			return "worktrees retained (coding tree could not be verified)"
		}
		if err := review.Remove(ctx, workspace.Revision{SHA: t.ReviewSHA}); err != nil {
			return "worktrees retained (review cleanup failed)"
		}
	} else if t.RunWorkspace != "" && t.RunWorkspace != path {
		return "worktrees retained (unexpected run path)"
	}
	if err := coding.Remove(ctx, expected); err != nil {
		if t.ReviewSHA != "" {
			return "review tree removed, coding tree retained (cleanup failed)"
		}
		return "coding tree retained (cleanup failed)"
	}
	if t.ReviewSHA == "" {
		return "coding tree removed"
	}
	return "coding and review trees removed"
}
