package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

const reviewQuery = `query Revision($owner: String!, $name: String!, $issue: Int!, $number: Int!,
  $commentCursor: String, $readComments: Boolean!, $reviewCursor: String, $threadCursor: String, $readReviews: Boolean!, $readThreads: Boolean!) {
  repository(owner: $owner, name: $name) {
    databaseId nameWithOwner
    issue(number: $issue) { number state title }
    pullRequest(number: $number) {
      number state updatedAt mergeable mergedBy { __typename }
      headRefName headRefOid headRef { target { oid } } headRepository { databaseId }
      baseRefName baseRefOid baseRef { target { oid } } baseRepository { databaseId }
      author { __typename ... on Bot { databaseId } ... on User { databaseId } }
      comments(first: 20, after: $commentCursor) @include(if: $readComments) {
        nodes { id body author { ... on User { databaseId } } }
        pageInfo { hasNextPage endCursor }
      }
      reviews(first: 100, after: $reviewCursor) @include(if: $readReviews) {
        nodes {
          id state body submittedAt commit { oid }
          author { __typename ... on Bot { databaseId } ... on User { databaseId } }
        }
        pageInfo { hasNextPage endCursor }
      }
      reviewThreads(first: 100, after: $threadCursor) @include(if: $readThreads) {
        nodes { id isResolved }
        pageInfo { hasNextPage endCursor }
      }
    }
  }
}`

type reviewPage struct {
	DatabaseID    int64
	NameWithOwner string
	Issue         struct {
		Number       int64
		State, Title string
	}
	PullRequest struct {
		reviewSnapshot
		Comments      pullConnection[conversationComment]
		Reviews       pullConnection[formalReview]
		ReviewThreads pullConnection[reviewThread]
	}
}

type conversationComment struct {
	ID, Body string
	Author   struct{ DatabaseID int64 }
}

type reviewThread struct {
	ID         string
	IsResolved *bool
}

// Keep the comment page small enough for the bounded response reader even
// when full test logs expand during JSON escaping.
type reviewResponse struct {
	Data   struct{ Repository reviewPage }
	Errors []json.RawMessage
}

func (s *TokenSource) readReviewPage(ctx context.Context, variables map[string]any) (reviewPage, error) {
	request := map[string]any{"query": reviewQuery, "variables": variables}
	var response reviewResponse
	var headers http.Header
	if err := s.read(ctx, http.MethodPost, "/graphql", request, &response, &headers); err != nil {
		return reviewPage{}, fmt.Errorf("read GitHub review evidence: %w", err)
	}
	if len(response.Errors) != 0 {
		return reviewPage{}, graphFailure(response.Errors, ErrReviewUncertain, headers)
	}
	return response.Data.Repository, nil
}
