package gitlab

import (
	"context"
	"fmt"
	"net/http"

	"github.com/xiefenga/batonic/internal/platform"
)

// WithdrawQueue cancels the original train only after verifying the MR,
// train ID and submitting project bot. A missing train is inconclusive.
func (m *Merger) WithdrawQueue(ctx context.Context, w platform.MergeWrite, receipt string, claim func() bool) bool {
	if !w.Queue || !w.Valid() || w.Identity != m.identity || m.token == "" || receipt == "" || claim == nil {
		return false
	}
	r := Reader{client: m.client, binding: Binding{ProjectID: m.identity.RepositoryID, Bot: Bot{ID: m.identity.CoderID}}}
	p := w.PullRequest
	base := fmt.Sprintf("%s/api/v4/projects/%d", m.identity.Host, m.identity.RepositoryID)
	endpoint := fmt.Sprintf("%s/merge_requests/%d", base, p.Number)
	var mr mergeRequest
	if _, err := r.request(ctx, http.MethodGet, endpoint, m.token, &mr); err != nil || !r.matches(mr, p) || mr.State != "opened" {
		return false
	}
	var entry struct {
		trainEntry
		User   account
		Target string `json:"target_branch"`
	}
	train := fmt.Sprintf("%s/merge_trains/merge_requests/%d", base, p.Number)
	if _, err := r.request(ctx, http.MethodGet, train, m.token, &entry); err != nil {
		return false
	}
	got := entry.receipt(m.identity.RepositoryID, p.Number)
	if !got.Queued || got.ID != receipt || entry.Target != p.Target || entry.User.ID != m.identity.MergerID || !claim() {
		return false
	}
	var out struct {
		mergeRequest
		Auto *bool `json:"merge_when_pipeline_succeeds"`
	}
	_, err := r.request(ctx, http.MethodPost, endpoint+"/cancel_auto_merge", m.token, &out)
	return err == nil && r.matches(out.mergeRequest, p) && out.ID == mr.ID && out.State == "opened" && out.Auto != nil && !*out.Auto
}
