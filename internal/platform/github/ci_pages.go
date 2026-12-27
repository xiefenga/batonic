package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

type ciRecord struct {
	ID      int64
	Attempt int64 `json:"run_attempt"`
}

func (r ciRecord) identity() ciRecord { return r }

// GitHub wraps each paginated CI list in a named array and a total_count.
// Both the links and count must agree before a result can authorize work.
func ciPages[T interface{ identity() ciRecord }](ctx context.Context, s *TokenSource, path, filters, field, commit string) ([]T, error) {
	total := -1
	seen := make(map[ciRecord]bool)
	var rows []T
	for page := 1; ; page++ {
		token, err := s.PollingToken(ctx)
		if err != nil {
			return nil, err
		}
		target := fmt.Sprintf("%s?per_page=100&page=%d", path, page)
		if filters != "" {
			target += "&" + filters
		}
		var data map[string]json.RawMessage
		var headers http.Header
		if err := s.api.requestWithHeaders(ctx, http.MethodGet, target, token, nil, &data, &headers); err != nil {
			return nil, err
		}
		var items []T
		var count *int
		if json.Unmarshal(data["total_count"], &count) != nil || count == nil || *count < 0 || json.Unmarshal(data[field], &items) != nil || items == nil || len(items) > 100 {
			return nil, errors.New("malformed CI page")
		}
		if commit != "" {
			var sha string
			if json.Unmarshal(data["sha"], &sha) != nil || sha != commit {
				return nil, errors.New("commit statuses refer to another head")
			}
		}
		if total < 0 {
			total = *count
		}
		if total != *count || len(rows)+len(items) > total {
			return nil, errors.New("CI page count changed")
		}
		next, err := hasNextIssuePage(headers, path, s.binding.RepositoryID, page)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			key := item.identity()
			if key.ID <= 0 || seen[key] {
				return nil, errors.New("invalid or repeated CI record")
			}
			seen[key] = true
		}
		rows = append(rows, items...)
		if next != (len(rows) < total) || next && len(items) == 0 {
			return nil, errors.New("incomplete CI pagination")
		}
		if !next {
			return rows, nil
		}
	}
}
