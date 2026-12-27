// Package github implements Batonic's GitHub adapter.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

type api struct {
	transport http.RoundTripper
}

type statusError int

func (s statusError) Error() string {
	return fmt.Sprintf("GitHub API returned HTTP %d", s)
}

// Keep credentials on the GitHub API origin. HTTP errors may contain
// authorization headers, callback codes or response bodies.
func (a api) request(ctx context.Context, method, path, bearer string, body, result any) error {
	return a.requestWithHeaders(ctx, method, path, bearer, body, result, nil)
}

func (a api) requestWithHeaders(ctx context.Context, method, path, bearer string, body, result any, headers *http.Header) error {
	var payload []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return errors.New("cannot encode GitHub API request")
		}
		payload = b
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, bytes.NewReader(payload))
	if err != nil {
		return errors.New("invalid GitHub API request")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	client := http.Client{
		Transport: a.transport,
		Timeout:   30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("GitHub API request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || headers != nil && resp.StatusCode != http.StatusOK {
		return statusError(resp.StatusCode)
	}
	limit := int64(1 << 20)
	if headers != nil {
		// A page can include the full body of every issue or comment.
		limit = 16 << 20
		*headers = resp.Header
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(data)) > limit || json.Unmarshal(data, result) != nil {
		return errors.New("invalid GitHub API response")
	}
	return nil
}
