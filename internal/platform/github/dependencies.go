package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/xiefenga/batonic/internal/platform"
)

type blockerRow struct {
	Dependencies  dependencySummary `json:"issue_dependencies_summary"`
	ID, Number    int64
	RepositoryURL string `json:"repository_url"`
}

// Blockers reads only incoming native dependencies using the polling token.
func (s *TokenSource) Blockers(ctx context.Context, repo string, number int64) ([]platform.Dependency, error) {
	if _, err := repoName(repo); err != nil || number <= 0 {
		return nil, ErrPullRequestUncertain
	}
	path := fmt.Sprintf("/repos/%s/issues/%d/dependencies/blocked_by", repo, number)
	var out []platform.Dependency
	err := issuePages(ctx, s, path, "", func(rows []blockerRow) error {
		for _, row := range rows {
			name, ok := strings.CutPrefix(row.RepositoryURL, "https://api.github.com/repos/")
			if !ok || row.ID <= 0 || row.Number <= 0 {
				return ErrPullRequestUncertain
			}
			out = append(out, platform.Dependency{Number: row.Number, ID: row.ID, BlockedBy: row.Dependencies.BlockedBy, External: !strings.EqualFold(name, repo)})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

const dependencyChanges = `query DependencyChanges($owner: String!, $name: String!, $number: Int!, $after: String) {
 repository(owner: $owner, name: $name) {
   databaseId nameWithOwner defaultBranchRef { name }
   issue(number: $number) {
     fullDatabaseId number
     closedByPullRequestsReferences(first: 50, after: $after, includeClosedPrs: true) {
       nodes { number state baseRefName baseRepository { databaseId } }
       pageInfo { endCursor hasNextPage }
     }
   }
 }
}`

type dependencyIssue struct {
	FullDatabaseID                 json.Number
	Number                         int64
	ClosedByPullRequestsReferences pullConnection[pullIdentity]
}

// ClosingChanges includes closed PRs so closure cannot be confused with merge.
func (s *TokenSource) ClosingChanges(ctx context.Context, repo string, ref platform.Dependency) ([]platform.ClosingChange, error) {
	var pages pullPages
	var out []platform.ClosingChange
	for {
		r, err := s.pullQuery(ctx, dependencyChanges, map[string]any{"number": ref.Number, "after": pages.cursor}, repo)
		if err != nil {
			return nil, err
		}
		id, err := r.Issue.FullDatabaseID.Int64()
		if err != nil || ref.External || id != ref.ID || r.Issue.Number != ref.Number {
			return nil, ErrPullRequestUncertain
		}
		links := r.Issue.ClosedByPullRequestsReferences
		more, err := links.advance(&pages)
		if err != nil {
			return nil, err
		}
		for _, p := range links.Nodes {
			if p.BaseRepository.DatabaseID != s.binding.RepositoryID || p.Number <= 0 || p.BaseRefName == "" || (p.State != "OPEN" && p.State != "CLOSED" && p.State != "MERGED") {
				return nil, ErrPullRequestUncertain
			}
			out = append(out, platform.ClosingChange{Number: p.Number, Target: p.BaseRefName, Merged: p.State == "MERGED"})
		}
		if !more {
			return out, nil
		}
	}
}
