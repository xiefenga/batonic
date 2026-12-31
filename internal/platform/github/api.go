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

	"github.com/xiefenga/batonic/internal/platform"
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
		return platform.ErrTransient
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || headers != nil && resp.StatusCode != http.StatusOK {
		if resp.StatusCode == 403 && (resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "") {
			return platform.WithRetryHint(platform.ErrRateLimit, resp.Header, time.Now())
		}
		return platform.WithRetryHint(platform.HTTPFailure(resp.StatusCode, statusError(resp.StatusCode)), resp.Header, time.Now())
	}
	limit := int64(1 << 20)
	if headers != nil {
		*headers = resp.Header
	}
	_, reviewPage := result.(*reviewResponse)
	if headers != nil && (method == http.MethodGet || reviewPage) {
		// A page can include the full body of every issue or comment.
		limit = 16 << 20
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return platform.ErrTransient
	}
	if int64(len(data)) > limit || json.Unmarshal(data, result) != nil {
		return errors.New("invalid GitHub API response")
	}
	return nil
}

// Only safe reads (including GraphQL queries) may renew after rejection.
// A concurrent successful renewal must not be evicted by a late 401.
func (s *TokenSource) read(ctx context.Context, method, path string, body, result any, headers *http.Header) error {
	token, err := s.PollingToken(ctx)
	if err != nil {
		return err
	}
	err = s.api.requestWithHeaders(ctx, method, path, token, body, result, headers)
	if !errors.Is(err, platform.ErrCredential) || s.key == nil {
		return err
	}
	select {
	case s.gate <- struct{}{}:
		if s.poller.token == token {
			s.poller = credential{}
		}
		<-s.gate
	case <-ctx.Done():
		return ctx.Err()
	}
	next, err := s.PollingToken(ctx)
	if err != nil {
		return err
	}
	return s.api.requestWithHeaders(ctx, method, path, next, body, result, headers)
}

func graphFailure(rows []json.RawMessage, fallback error, headers http.Header) error {
	for _, row := range rows {
		var item struct{ Type string }
		if json.Unmarshal(row, &item) != nil || item.Type != "RATE_LIMITED" {
			return fallback
		}
	}
	return platform.WithRetryHint(platform.ErrRateLimit, headers, time.Now())
}
