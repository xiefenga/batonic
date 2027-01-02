package github

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"

	"github.com/xiefenga/batonic/internal/platform"
)

// PullRequest contains verified evidence from the registered GitHub repository.
type PullRequest = platform.PullRequest

// ErrPullRequestUncertain means the caller must pause before another write.
var ErrPullRequestUncertain = errors.New("verify GitHub issue links, Coder, repository, branches and commit before retrying pull request discovery")

// DiscoverPullRequest checks every open PR using the Coder's read-only token.
// Empty branch and SHA select preflight before a workspace exists. Preflight
// cannot establish a match, so any related PR requires manual reconciliation.
// Only (nil, nil) means no candidate was found.
func (s *TokenSource) DiscoverPullRequest(ctx context.Context, repo string, issue int64, target, branch, sha string) (*PullRequest, error) {
	return s.discover(ctx, repo, issue, target, branch, sha, false)
}

// RecoverPullRequest also checks for merged or closed work before the first local PR save.
func (s *TokenSource) RecoverPullRequest(ctx context.Context, repo string, issue int64, target, branch, sha string) (*PullRequest, error) {
	pr, err := s.DiscoverPullRequest(ctx, repo, issue, target, branch, sha)
	if err != nil || pr != nil || branch == "" {
		return pr, err
	}
	return s.discover(ctx, repo, issue, target, branch, sha, true)
}

func (s *TokenSource) discover(ctx context.Context, repo string, issue int64, target, branch, sha string, history bool) (*PullRequest, error) {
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
	closing := closingDirective(repo, issue)
	var match *PullRequest
	var defaultBranch string
	var pages pullPages
	for {
		query, state := listPulls, "OPEN"
		params := map[string]any{"after": pages.cursor}
		if history {
			query, state = listHistory, "MERGED"
			params["branch"] = branch
		}
		result, err := s.pullQuery(ctx, query, params, repo)
		if err != nil {
			return nil, err
		}
		if defaultBranch != "" && defaultBranch != result.DefaultBranchRef.Name {
			return nil, ErrPullRequestUncertain
		}
		defaultBranch = result.DefaultBranchRef.Name
		for _, node := range result.PullRequests.Nodes {
			closed := history && node.State == "CLOSED"
			if node.Number <= 0 || (!closed && node.State != state) || node.Body == nil {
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
			// Default-target PRs can mention other work in prose. A closing
			// directive without its native link may still be propagating,
			// so keep it as a candidate but never accept it by itself.
			bodyEvidence := reference
			if target == defaultBranch && node.BaseRefName == defaultBranch && node.BaseRepository.DatabaseID == s.binding.RepositoryID {
				bodyEvidence = closing
			}
			explicit := bodyEvidence.MatchString(*node.Body)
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
			if closed || !validLink || !sameBranch || !node.matches(s.binding, target, sha) || (match != nil && match.Number != node.Number) {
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
	return pr.Author.Kind == binding.authorKind() && pr.Author.DatabaseID == binding.BotID &&
		pr.BaseRepository.DatabaseID == binding.RepositoryID && pr.BaseRefName == target &&
		pr.HeadRefOID == sha && (pr.State == "MERGED" || pr.HeadRef.Target.OID == sha)
}

// Require a complete local shorthand, qualified name or GitHub issue URL.
// A suffix of another repository's reference is never local evidence.
func issueReference(repo string, issue int64) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(^|[[:space:](\[,:（，：])` + localIssuePattern(repo, issue))
}

func closingDirective(repo string, issue int64) *regexp.Regexp {
	return regexp.MustCompile(`(?i)\b(close[sd]?|fix(es|ed)?|resolve[sd]?)\b[[:space:]]*:?[[:space:]]*` + localIssuePattern(repo, issue))
}

func localIssuePattern(repo string, issue int64) string {
	full := regexp.QuoteMeta(repo)
	return fmt.Sprintf(`((%s)?#|https://github\.com/%s/issues/)%d($|[[:space:])\],.;:!?），。；：！？])`, full, full, issue)
}

// CheckFetchWork rejects open work and any linked merge into the selected
// target that cannot be proved to predate the initial coding attempt.
func (s *TokenSource) CheckFetchWork(ctx context.Context, repo string, issue int64, target, initial, tip string) error {
	if !reviewOID(initial) || !reviewOID(tip) {
		return ErrPullRequestUncertain
	}
	pr, err := s.DiscoverPullRequest(ctx, repo, issue, target, "", "")
	if err != nil {
		return err
	}
	if pr != nil {
		return ErrPullRequestUncertain
	}
	if initial == tip {
		return nil
	}
	reference := issueReference(repo, issue)
	closingBody := closingDirective(repo, issue)
	// A PR can both close and mention the issue. Compare it once per
	// preflight, retaining only its identity and merge evidence.
	seen := make(map[int64]fetchPull)
	check := func(node fetchPull) error {
		node.Body, node.Kind = nil, ""
		if previous, ok := seen[node.Number]; ok {
			if previous != node {
				return ErrPullRequestUncertain
			}
			return nil
		}
		seen[node.Number] = node
		return s.checkLinkedMerge(ctx, repo, target, initial, tip, node)
	}
	var closing, mentions pullPages
	var issueID int64
	moreClosing, moreMentions := true, true
	for moreClosing || moreMentions {
		result, err := s.pullQuery(ctx, fetchLinks, map[string]any{
			"number": issue, "closing": moreClosing, "mentions": moreMentions,
			"afterClosing": closing.cursor, "afterMentions": mentions.cursor,
		}, repo)
		if err != nil {
			return err
		}
		row := result.FetchIssue
		id, err := row.FullDatabaseID.Int64()
		if err != nil || id <= 0 || row.Number != issue || issueID != 0 && issueID != id {
			return ErrPullRequestUncertain
		}
		issueID = id
		if moreClosing {
			moreClosing, err = row.Closing.advance(&closing)
			if err != nil {
				return err
			}
			for _, node := range row.Closing.Nodes {
				if err := check(node); err != nil {
					return err
				}
			}
		}
		if moreMentions {
			moreMentions, err = row.Mentions.advance(&mentions)
			if err != nil {
				return err
			}
			for _, event := range row.Mentions.Nodes {
				node := event.Source
				if node.Kind == "Issue" {
					continue
				}
				if node.Kind != "PullRequest" || node.Body == nil || node.BaseRepository.DatabaseID <= 0 {
					return ErrPullRequestUncertain
				}
				bodyEvidence := reference
				if target == result.DefaultBranchRef.Name && node.BaseRefName == target {
					bodyEvidence = closingBody
				}
				if node.BaseRepository.DatabaseID == s.binding.RepositoryID && bodyEvidence.MatchString(*node.Body) {
					if err := check(node); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func (s *TokenSource) checkLinkedMerge(ctx context.Context, repo, target, initial, tip string, node fetchPull) error {
	if node.Number <= 0 || node.BaseRepository.DatabaseID != s.binding.RepositoryID || node.BaseRefName == "" {
		return ErrPullRequestUncertain
	}
	if node.State == "CLOSED" {
		return nil
	}
	if node.State != "MERGED" {
		return ErrPullRequestUncertain
	}
	if node.BaseRefName != target {
		return nil
	}
	merge := node.MergeCommit.OID
	if !reviewOID(merge) || merge == tip {
		return ErrPullRequestUncertain
	}
	if merge == initial {
		return nil
	}
	return s.fastForward(ctx, repo, merge, initial)
}
