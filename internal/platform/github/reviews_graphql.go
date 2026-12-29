package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

const reviewQuery = `query Revision($owner: String!, $name: String!, $issue: Int!, $number: Int!,
  $reviewCursor: String, $threadCursor: String, $readReviews: Boolean!, $readThreads: Boolean!) {
  repository(owner: $owner, name: $name) {
    databaseId nameWithOwner
    issue(number: $issue) { number state }
    pullRequest(number: $number) {
      number state updatedAt mergeable mergedBy { __typename }
      headRefName headRefOid headRef { target { oid } } headRepository { databaseId }
      baseRefName baseRefOid baseRef { target { oid } } baseRepository { databaseId }
      author { __typename ... on Bot { databaseId } }
      reviews(first: 100, after: $reviewCursor) @include(if: $readReviews) {
        nodes {
          id state submittedAt commit { oid }
          author { __typename ... on Bot { databaseId } }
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
		Number int64
		State  string
	}
	PullRequest struct {
		reviewSnapshot
		Reviews       pullConnection[formalReview]
		ReviewThreads pullConnection[reviewThread]
	}
}

type reviewThread struct {
	ID         string
	IsResolved *bool
}

func (s *TokenSource) readReviewPage(ctx context.Context, variables map[string]any) (reviewPage, error) {
	token, err := s.PollingToken(ctx)
	if err != nil {
		return reviewPage{}, err
	}
	request := map[string]any{"query": reviewQuery, "variables": variables}
	var response struct {
		Data   struct{ Repository reviewPage }
		Errors []json.RawMessage
	}
	if err := s.api.request(ctx, http.MethodPost, "/graphql", token, request, &response); err != nil {
		return reviewPage{}, fmt.Errorf("read GitHub review evidence: %w", err)
	}
	if len(response.Errors) != 0 {
		return reviewPage{}, ErrReviewUncertain
	}
	return response.Data.Repository, nil
}
