package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// issuePages uses the same repository and filters throughout a scan. Never
// send a credential to a URL supplied in a response header.
func issuePages[T any](ctx context.Context, s *TokenSource, path, filters string, visit func([]T) error) error {
	const size = 100
	for page := 1; ; page++ {
		token, err := s.PollingToken(ctx)
		if err != nil {
			return err
		}
		target := fmt.Sprintf("%s?per_page=%d&page=%d", path, size, page)
		if filters != "" {
			target += "&" + filters
		}
		var items []T
		var headers http.Header
		if err := s.api.requestWithHeaders(ctx, http.MethodGet, target, token, nil, &items, &headers); err != nil {
			return err
		}
		if items == nil || len(items) > size {
			return errors.New("invalid GitHub page")
		}
		next, err := hasNextIssuePage(headers, path, s.binding.RepositoryID, page)
		if err != nil {
			return err
		}
		if next && len(items) == 0 {
			return errors.New("empty intermediate GitHub page")
		}
		if err := visit(items); err != nil {
			return err
		}
		if !next && len(items) < size {
			return nil
		}
	}
}

func hasNextIssuePage(headers http.Header, path string, repoID int64, page int) (bool, error) {
	bad := errors.New("invalid GitHub pagination link")
	next, more := false, false
	// GitHub can return the numeric repository route in Link headers.
	parts := strings.SplitN(path, "/", 5)
	if len(parts) != 5 {
		return false, bad
	}
	numeric := fmt.Sprintf("/repositories/%d/%s", repoID, parts[4])
	for _, value := range headers.Values("Link") {
		for link := range strings.SplitSeq(value, ",") {
			raw, rel, ok := strings.Cut(strings.TrimSpace(link), ";")
			if !ok || !strings.HasPrefix(raw, "<") || !strings.HasSuffix(raw, ">") {
				return false, bad
			}
			u, err := url.Parse(raw[1 : len(raw)-1])
			if err != nil || u.Scheme != "https" || u.Host != "api.github.com" || u.User != nil || u.Fragment != "" || u.Path != path && u.Path != numeric {
				return false, bad
			}
			q, err := url.ParseQuery(u.RawQuery)
			if err != nil || len(q["page"]) != 1 {
				return false, bad
			}
			n, err := strconv.Atoi(q.Get("page"))
			if err != nil || n < 1 {
				return false, bad
			}
			switch strings.TrimSpace(rel) {
			case `rel="next"`:
				if next || n != page+1 {
					return false, bad
				}
				next = true
			case `rel="last"`:
				more = n > page
			case `rel="first"`, `rel="prev"`:
			default:
				return false, bad
			}
		}
	}
	if more && !next {
		return false, bad
	}
	return next, nil
}
