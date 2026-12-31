package github

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/xiefenga/batonic/internal/platform"
)

// WithdrawQueue removes only a verified Merger entry. The async receipt
// identifies the admission request, not the GraphQL queue entry.
func (m *Merger) WithdrawQueue(ctx context.Context, w platform.MergeWrite, receipt string, claim func() bool) bool {
	if !w.Queue || !w.Valid() || w.Identity != m.identity || m.token == "" || claim == nil {
		return false
	}
	p := w.PullRequest
	if receipt != "" {
		r, err := m.QueueResult(ctx, p.Number, receipt)
		if err != nil || !r.Queued || r.ID != receipt {
			return false
		}
	}
	owner, name, ok := strings.Cut(m.identity.Repository, "/")
	if !ok {
		return false
	}
	const query = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){databaseId pullRequest(number:$number){id number state baseRefName headRefName headRefOid author{... on Bot{databaseId}} headRepository{databaseId} mergeQueueEntry{id enqueuer{... on Bot{databaseId}}}}}}`
	var result struct {
		Errors []json.RawMessage
		Data   struct {
			Repository struct {
				DatabaseID  int64
				PullRequest struct {
					ID, State, BaseRefName, HeadRefName, HeadRefOid string
					Number                                          int64
					HeadRepository, Author                          struct{ DatabaseID int64 }
					MergeQueueEntry                                 struct {
						ID       string
						Enqueuer struct{ DatabaseID int64 }
					}
				}
			}
		}
	}
	body := map[string]any{"query": query, "variables": map[string]any{"owner": owner, "name": name, "number": p.Number}}
	if m.api.request(ctx, http.MethodPost, "/graphql", m.token, body, &result) != nil || len(result.Errors) > 0 {
		return false
	}
	repo := result.Data.Repository
	pr := repo.PullRequest
	entry := pr.MergeQueueEntry
	if repo.DatabaseID != m.identity.RepositoryID || pr.HeadRepository.DatabaseID != repo.DatabaseID || pr.ID == "" || pr.Number != p.Number || pr.State != "OPEN" || pr.Author.DatabaseID != m.identity.CoderID || pr.BaseRefName != p.Target || pr.HeadRefName != p.Branch || pr.HeadRefOid != p.HeadSHA || entry.ID == "" || entry.Enqueuer.DatabaseID != m.identity.MergerID || !claim() {
		return false
	}
	var out struct {
		Errors []json.RawMessage
		Data   struct {
			DequeuePullRequest struct{ MergeQueueEntry struct{ ID string } }
		}
	}
	body = map[string]any{"query": `mutation($id:ID!){dequeuePullRequest(input:{id:$id}){mergeQueueEntry{id}}}`, "variables": map[string]string{"id": pr.ID}}
	return m.api.request(ctx, http.MethodPost, "/graphql", m.token, body, &out) == nil && len(out.Errors) == 0 && out.Data.DequeuePullRequest.MergeQueueEntry.ID == entry.ID
}
