package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Keep Markdown pages small because the API reader caps response size.
// Use native repository connections, not eventually indexed issue search.
const pullFields = `
  number state body headRefName baseRefName headRefOid
  headRef { target { oid } }
  author { __typename ... on Bot { databaseId } ... on User { databaseId } }
  baseRepository { databaseId }
  headRepository { databaseId }
`

const issueLinks = `{
  nodes { number repository { databaseId } }
  pageInfo { endCursor hasNextPage }
}`

const listPulls = `query OpenPulls($owner: String!, $name: String!, $after: String) {
  repository(owner: $owner, name: $name) {
    databaseId nameWithOwner defaultBranchRef { name }
    pullRequests(states: [OPEN], first: 8, after: $after, orderBy: {field: CREATED_AT, direction: ASC}) {
      nodes {` + pullFields + `
        closingIssuesReferences(first: 50) ` + issueLinks + `
      }
      pageInfo { endCursor hasNextPage }
    }
  }
}`

const listHistory = `query PullHistory($owner: String!, $name: String!, $branch: String!, $after: String) {
  repository(owner: $owner, name: $name) {
    databaseId nameWithOwner defaultBranchRef { name }
    pullRequests(states: [MERGED, CLOSED], headRefName: $branch, first: 8, after: $after) {
      nodes {` + pullFields + `
        closingIssuesReferences(first: 50) ` + issueLinks + `
      }
      pageInfo { endCursor hasNextPage }
    }
  }
}`

// Closing references alone miss explicit mentions on non-default branches.
// Page the two issue connections independently without scanning branch history.
const fetchLinks = `query FetchLinks($owner: String!, $name: String!, $number: Int!,
  $closing: Boolean!, $mentions: Boolean!, $afterClosing: String, $afterMentions: String) {
  repository(owner: $owner, name: $name) {
    databaseId nameWithOwner defaultBranchRef { name }
    fetchIssue: issue(number: $number) {
      number fullDatabaseId
      closing: closedByPullRequestsReferences(first: 50, after: $afterClosing, includeClosedPrs: true) @include(if: $closing) {
        nodes { ...FetchPull }
        pageInfo { endCursor hasNextPage }
      }
      mentions: timelineItems(itemTypes: [CROSS_REFERENCED_EVENT], first: 8, after: $afterMentions) @include(if: $mentions) {
        nodes { ... on CrossReferencedEvent { source { __typename ... on PullRequest { body ...FetchPull } } } }
        pageInfo { endCursor hasNextPage }
      }
    }
  }
}
fragment FetchPull on PullRequest {
  number state baseRefName baseRepository { databaseId } mergeCommit { oid }
}`

type fetchPull struct {
	Kind               string `json:"__typename"`
	Number             int64
	State, BaseRefName string
	BaseRepository     struct{ DatabaseID int64 }
	MergeCommit        struct{ OID string }
	Body               *string
}

type fetchIssue struct {
	Number         int64
	FullDatabaseID json.Number
	Closing        pullConnection[fetchPull]
	Mentions       pullConnection[struct{ Source fetchPull }]
}

const moreLinks = `query ClosingIssues($owner: String!, $name: String!, $number: Int!, $cursor: String!) {
  repository(owner: $owner, name: $name) {
    databaseId nameWithOwner defaultBranchRef { name }
    pullRequest(number: $number) {` + pullFields + `
      closingIssuesReferences(first: 50, after: $cursor) ` + issueLinks + `
    }
  }
}`

type pullRepository struct {
	Issue            dependencyIssue
	FetchIssue       fetchIssue
	DatabaseID       int64
	NameWithOwner    string
	DefaultBranchRef struct{ Name string }
	PullRequests     pullConnection[pullNode]
	PullRequest      pullNode
}

type pullNode struct {
	pullIdentity
	Body                    *string
	ClosingIssuesReferences pullConnection[issueLink]
}

// pullIdentity deliberately excludes the body and cursor. It is comparable
// across overlapping pages without retaining potentially sensitive Markdown.
type pullIdentity struct {
	Number                                      int64
	State, HeadRefName, BaseRefName, HeadRefOID string
	Author                                      struct {
		Kind       string `json:"__typename"`
		DatabaseID int64
	}
	BaseRepository, HeadRepository struct{ DatabaseID int64 }
	HeadRef                        struct{ Target struct{ OID string } }
}

type issueLink struct {
	Number     int64
	Repository struct{ DatabaseID int64 }
}

type pullConnection[T any] struct {
	Nodes    []T
	PageInfo struct {
		HasNextPage *bool
		EndCursor   string
	}
}

type pullPages struct {
	cursor *string
	seen   map[string]bool
}

func (c pullConnection[T]) advance(p *pullPages) (bool, error) {
	page := c.PageInfo
	if c.Nodes == nil || page.HasNextPage == nil {
		return false, ErrPullRequestUncertain
	}
	if !*page.HasNextPage {
		return false, nil
	}
	if len(c.Nodes) == 0 || page.EndCursor == "" || p.seen[page.EndCursor] {
		return false, ErrPullRequestUncertain
	}
	if p.seen == nil {
		p.seen = make(map[string]bool)
	}
	p.seen[page.EndCursor] = true
	p.cursor = &page.EndCursor
	return true, nil
}

func (s *TokenSource) pullQuery(ctx context.Context, query string, variables map[string]any, repo string) (pullRepository, error) {
	variables["owner"], variables["name"], _ = strings.Cut(repo, "/")
	request := map[string]any{"query": query, "variables": variables}
	var response struct {
		Data   struct{ Repository pullRepository }
		Errors []json.RawMessage
	}
	var headers http.Header
	if err := s.read(ctx, http.MethodPost, "/graphql", request, &response, &headers); err != nil {
		return pullRepository{}, fmt.Errorf("read GitHub pull requests: %w", err)
	}
	r := response.Data.Repository
	if len(response.Errors) > 0 {
		return pullRepository{}, graphFailure(response.Errors, ErrPullRequestUncertain, headers)
	}
	if r.DatabaseID != s.binding.RepositoryID || !strings.EqualFold(r.NameWithOwner, repo) || r.DefaultBranchRef.Name == "" {
		return pullRepository{}, ErrPullRequestUncertain
	}
	return r, nil
}

func (s *TokenSource) linksIssue(ctx context.Context, repo, defaultBranch string, node pullNode, issue int64) (bool, error) {
	var pages pullPages
	for {
		links := node.ClosingIssuesReferences
		more, err := links.advance(&pages)
		if err != nil {
			return false, err
		}
		for _, ref := range links.Nodes {
			if ref.Number <= 0 || ref.Repository.DatabaseID <= 0 {
				return false, ErrPullRequestUncertain
			}
			if ref.Number == issue && ref.Repository.DatabaseID == s.binding.RepositoryID {
				return true, nil
			}
		}
		if !more {
			return false, nil
		}
		params := map[string]any{"number": node.Number, "cursor": pages.cursor}
		result, err := s.pullQuery(ctx, moreLinks, params, repo)
		if err != nil {
			return false, err
		}
		next := result.PullRequest
		if result.DefaultBranchRef.Name != defaultBranch || next.pullIdentity != node.pullIdentity || next.Body == nil || *next.Body != *node.Body {
			return false, ErrPullRequestUncertain
		}
		node = next
	}
}
