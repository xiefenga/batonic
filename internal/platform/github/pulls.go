package github

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
)

// PullRequest contains verified evidence from the registered GitHub repository.
type PullRequest struct {
	Number                  int64
	Branch, Target, HeadSHA string
}

// ErrPullRequestUncertain means the caller must pause before another write.
var ErrPullRequestUncertain = errors.New("verify GitHub issue links, Coder, repository, branches and commit before retrying pull request discovery")

// DiscoverPullRequest checks every open PR using the Coder's read-only token.
// Empty branch and SHA select preflight before a workspace exists. Preflight
// cannot establish a match, so any related PR requires manual reconciliation.
// Only (nil, nil) means no candidate was found.
func (s *TokenSource) DiscoverPullRequest(ctx context.Context, repo string, issue int64, target, branch, sha string) (*PullRequest, error) {
	if _, err := repoName(repo); err != nil {
		return nil, err
	}
	if s.binding.Role != Coder || issue < 1 || issue > math.MaxInt32 || target == "" || branch == target || (branch == "") != (sha == "") {
		return nil, errors.New("specify the registered GitHub Coder, issue, target and complete workspace revision")
	}
	if sha != "" {
		if b, err := hex.DecodeString(sha); err != nil || len(b) != 20 {
			return nil, errors.New("expected the full workspace commit SHA")
		}
	}
	seen := make(map[int64]pullIdentity)
	reference := issueReference(repo, issue)
	var match *PullRequest
	var defaultBranch string
	var pages pullPages
	for {
		result, err := s.pullQuery(ctx, listPulls, map[string]any{"after": pages.cursor}, repo)
		if err != nil {
			return nil, err
		}
		if defaultBranch != "" && defaultBranch != result.DefaultBranchRef.Name {
			return nil, ErrPullRequestUncertain
		}
		defaultBranch = result.DefaultBranchRef.Name
		for _, node := range result.PullRequests.Nodes {
			if node.Number <= 0 || node.State != "OPEN" || node.Body == nil {
				return nil, ErrPullRequestUncertain
			}
			if prev, ok := seen[node.Number]; ok && prev != node.pullIdentity {
				return nil, ErrPullRequestUncertain
			}
			seen[node.Number] = node.pullIdentity
			linked, err := s.linksIssue(ctx, repo, defaultBranch, node, issue)
			if err != nil {
				return nil, err
			}
			explicit := reference.MatchString(*node.Body)
			// A matching branch with a missing link is a possible partial
			// success. Never ask the Coder to open a second PR for it.
			sameBranch := branch != "" && node.HeadRefName == branch
			if sameBranch && node.HeadRepository.DatabaseID == 0 {
				return nil, ErrPullRequestUncertain
			}
			sameBranch = sameBranch && node.HeadRepository.DatabaseID == s.binding.RepositoryID
			if !linked && !explicit && !sameBranch {
				continue
			}
			validLink := linked
			if target != defaultBranch {
				validLink = explicit
			}
			if !validLink || !sameBranch || !node.matches(s.binding, target, sha) || (match != nil && match.Number != node.Number) {
				return nil, ErrPullRequestUncertain
			}
			match = &PullRequest{Number: node.Number, Branch: node.HeadRefName, Target: node.BaseRefName, HeadSHA: node.HeadRefOID}
		}
		more, err := result.PullRequests.advance(&pages)
		if err != nil {
			return nil, err
		}
		if !more {
			return match, nil
		}
	}
}

// GitHub retains headRefOid even after the branch has been deleted. Verify
// the current branch target independently before accepting a revision.
func (pr pullIdentity) matches(binding Binding, target, sha string) bool {
	return pr.Author.Kind == "Bot" && pr.Author.DatabaseID == binding.BotID &&
		pr.BaseRepository.DatabaseID == binding.RepositoryID && pr.BaseRefName == target &&
		pr.HeadRefOID == sha && pr.HeadRef.Target.OID == sha
}

// Require a complete local shorthand, qualified name or GitHub issue URL.
// A suffix of another repository's reference is never local evidence.
func issueReference(repo string, issue int64) *regexp.Regexp {
	full := regexp.QuoteMeta(repo)
	return regexp.MustCompile(fmt.Sprintf(`(?i)(^|[[:space:](\[,:（，：])((%s)?#|https://github\.com/%s/issues/)%d($|[[:space:])\],.;:!?），。；：！？])`, full, full, issue))
}
