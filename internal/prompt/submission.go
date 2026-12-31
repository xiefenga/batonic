package prompt

import "fmt"

// Submission continues a completed review without asking for a new verdict.
func Submission(r Revision) string {
	change := fmt.Sprintf("PR #%d", r.PullRequest)
	tool := fmt.Sprintf(`Use only "$BATONIC_TOOLS/gh" by absolute path. Verify the viewer login matches BATONIC_BOT_LOGIN. Use api repos/%s/pulls/%d/reviews with commit_id %s and the previously decided APPROVE or REQUEST_CHANGES event.`, r.Repository, r.PullRequest, r.HeadSHA)
	if r.ProjectID > 0 {
		change = fmt.Sprintf("MR !%d", r.PullRequest)
		tool = fmt.Sprintf("Use only managed glab api. Verify the registered Reviewer identity. For approval use -X POST 'projects/%d/merge_requests/%d/approve?sha=%s'. For required changes check existing blocking discussions first and post only missing Blocking: findings on this revision.", r.ProjectID, r.PullRequest, r.HeadSHA)
	}
	return fmt.Sprintf("Finish only the outstanding submission for %s in %s. Check prior submissions and current discussions first. Verify Reviewer identity, base %q, source %q and exact head %s before writing. Reuse your completed review if evidence is unchanged. Stop if there is no prior decision, evidence changed, a verdict already exists, identity or revision differs, or any write outcome is uncertain. Never repeat a submission or switch credentials. Do not edit, push or merge. %s", change, r.Repository, r.Target, r.Branch, r.HeadSHA, tool)
}
