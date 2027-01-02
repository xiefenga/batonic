package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
)

// Reader collects project evidence with the registered Coder token.
type Reader struct {
	binding Binding
	client  http.Client
	token   string
	labels  []string
}

// NewReader binds reads to a verified project and its corresponding credential.
// Pass the configured trigger labels to detect removal during MR linkage reads.
func NewReader(b Binding, token string, labels ...string) (*Reader, error) {
	if b.Role != "Coder" || b.ProjectID <= 0 || b.Bot.ID <= 0 || b.OwnerID <= 0 || (b.OwnerID == b.Bot.ID) != b.Personal ||
		b.Owner == "" || !b.ValidRepository() ||
		token == "" || strings.ContainsAny(token, " \r\n\t\x00") {
		return nil, errors.New("expected a registered GitLab Coder and project token")
	}
	client, err := b.client()
	if err != nil {
		return nil, err
	}
	return &Reader{binding: b, token: token, client: *client, labels: slices.Clone(labels)}, nil
}

type readStatus int

func (s readStatus) Error() string {
	return fmt.Sprintf("GitLab request returned HTTP %d", int(s))
}

func (r *Reader) get(ctx context.Context, path string, out any) (http.Header, error) {
	endpoint := fmt.Sprintf("%s/api/v4/projects/%d/%s", r.binding.Host, r.binding.ProjectID, path)
	return r.request(ctx, http.MethodGet, endpoint, r.token, out)
}

func (r *Reader) request(ctx context.Context, method, endpoint, token string, out any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return nil, errors.New("invalid GitLab endpoint")
	}
	r.binding.authenticate(req, token)
	res, err := r.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, platform.ErrTransient
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK && (method != http.MethodPost || res.StatusCode != http.StatusCreated) {
		return nil, platform.WithRetryHint(platform.HTTPFailure(res.StatusCode, readStatus(res.StatusCode)), res.Header, time.Now())
	}
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, platform.ErrTransient
	}
	if len(data) > limit || json.Unmarshal(data, out) != nil {
		return nil, errors.New("incomplete GitLab response")
	}
	return res.Header, nil
}

// Rebuild page URLs locally. Never send credentials to a pagination link.
func pages[T any](ctx context.Context, r *Reader, path string) ([]T, error) {
	return collectPages(ctx, r, path, func(rows *[]T) any { return rows })
}

func collectPages[T any](ctx context.Context, r *Reader, path string, envelope func(*[]T) any) ([]T, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	var all []T
	var total, count string
	for page := 1; page <= 1000; page++ {
		var rows []T
		h, err := r.get(ctx, fmt.Sprintf("%s%spage=%d&per_page=100", path, sep, page), envelope(&rows))
		if err != nil {
			// Only a first-page 404 can mean an optional endpoint is absent.
			// Losing a continuation invalidates the whole observation.
			if page > 1 && errors.Is(err, readStatus(http.StatusNotFound)) {
				return nil, errors.New("missing GitLab continuation page")
			}
			return nil, err
		}
		if n := h.Get("X-Total-Pages"); n != "" {
			if total != "" && total != n {
				return nil, errors.New("GitLab page count changed")
			}
			total = n
		}
		if n := h.Get("X-Total"); n != "" {
			if count != "" && count != n {
				return nil, errors.New("GitLab result count changed")
			}
			count = n
		}
		current, next := h.Get("X-Page"), h.Get("X-Next-Page")
		more := strings.Contains(h.Get("Link"), `rel="next"`)
		if rows == nil || len(rows) > 100 || current != "" && current != strconv.Itoa(page) || next != "" && next != strconv.Itoa(page+1) {
			return nil, errors.New("invalid GitLab page")
		}
		all = append(all, rows...)
		if next == "" && !more {
			if total != "" && total != strconv.Itoa(page) && (total != "0" || len(all) != 0) || count != "" && count != strconv.Itoa(len(all)) {
				return nil, errors.New("incomplete GitLab pages")
			}
			if len(rows) < 100 || h.Values("X-Next-Page") != nil || h.Get("X-Total-Pages") != "" {
				return all, nil
			}
		}
		if len(rows) == 0 {
			return nil, errors.New("empty intermediate GitLab page")
		}
	}
	return nil, errors.New("GitLab pagination limit exceeded")
}
