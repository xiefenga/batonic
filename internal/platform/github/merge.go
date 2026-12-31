package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
)

const mergerRole Role = "Merger"

// Merger never exposes the installation token or implements agent authentication.
type Merger struct {
	api      api
	identity platform.MergeIdentity
	token    string
}

// String redacts credentials.
func (*Merger) String() string { return "GitHub Merger (redacted)" }

// GoString redacts credentials in diagnostics.
func (m *Merger) GoString() string { return m.String() }

// NewMerger verifies the dedicated App and issues a repository-scoped token
// before the daemon's final evidence read.
func NewMerger(ctx context.Context, id platform.MergeIdentity, b Binding, keyPEM []byte) (*Merger, error) {
	if !id.Valid() || b.Role != mergerRole || b.Host != "github.com" || b.Host != id.Host || b.OwnerID != id.OwnerID || b.BotID != id.MergerID || b.RepositoryID != id.RepositoryID || b.AppID <= 0 || b.InstallationID <= 0 || strings.HasSuffix(id.Repository, "/.") || strings.HasSuffix(id.Repository, "/..") || !regexp.MustCompile(`^[a-zA-Z0-9-]+/[a-zA-Z0-9_.-]+$`).MatchString(id.Repository) {
		return nil, platform.ErrCredential
	}
	key, err := parseKey(keyPEM)
	if err != nil {
		return nil, err
	}
	source := TokenSource{binding: b, key: key, now: time.Now}
	grant, err := source.issue(ctx, false)
	if err != nil {
		return nil, err
	}
	return &Merger{source.api, id, grant.token}, nil
}

// Submit makes one request. Even an accepted response requires reconciliation.
// The daemon must exclude stacked changes before using merge-async.
func (m *Merger) Submit(ctx context.Context, w platform.MergeWrite) (platform.MergeReceipt, error) {
	if !w.Valid() || w.Identity != m.identity || m.token == "" {
		return platform.MergeReceipt{}, platform.ErrCredential
	}
	path := fmt.Sprintf("/repos/%s/pulls/%d/merge", m.identity.Repository, w.PullRequest.Number)
	body := map[string]string{"sha": w.PullRequest.HeadSHA}
	if w.Queue {
		path += "-async"
		body["merge_action"] = "merge_queue"
	} else {
		body["merge_method"] = w.Method
	}

	var result asyncResult
	if err := m.api.request(ctx, http.MethodPut, path, m.token, body, &result); err != nil {
		// A draft or closed PR is refused before an async request starts.
		if w.Queue && errors.Is(err, statusError(http.StatusBadRequest)) {
			return platform.MergeReceipt{Rejected: true}, nil
		}
		// Direct merge rejects a stale head. A queue conflict can instead
		// mean a request is already active, so retain its reservation.
		if !w.Queue && (errors.Is(err, statusError(http.StatusConflict)) || errors.Is(err, statusError(http.StatusMethodNotAllowed))) {
			return platform.MergeReceipt{Rejected: true}, nil
		}
		return platform.MergeReceipt{}, err
	}
	if w.Queue && result.Status == "pending" && validRequestID(result.Details.UUID) {
		return platform.MergeReceipt{ID: result.Details.UUID}, nil
	}
	return platform.MergeReceipt{Queued: w.Queue && result.Status == "enqueued"}, nil
}

type asyncResult struct {
	Status  string
	Details struct{ UUID string }
}

func validRequestID(id string) bool {
	return regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`).MatchString(id)
}

// QueueResult reads only the original asynchronous request. Expired
// requests and successful admissions cannot establish final merge state.
func (m *Merger) QueueResult(ctx context.Context, pr int64, id string) (platform.MergeReceipt, error) {
	if !validRequestID(id) || pr <= 0 || m.token == "" {
		return platform.MergeReceipt{}, platform.ErrCredential
	}
	path := fmt.Sprintf("/repos/%s/pulls/%d/merge-async/%s", m.identity.Repository, pr, id)
	var result asyncResult
	if err := m.api.request(ctx, http.MethodGet, path, m.token, nil, &result); err != nil {
		return platform.MergeReceipt{}, err
	}
	return platform.MergeReceipt{ID: id, Queued: result.Status == "enqueued", Rejected: result.Status == "failed"}, nil
}

// ConfirmMerge validates the original PR even when the write response was lost.
func (m *Merger) ConfirmMerge(ctx context.Context, w platform.MergeWrite) (bool, error) {
	if !w.Valid() || w.Identity != m.identity || m.token == "" {
		return false, platform.ErrCredential
	}
	p := w.PullRequest
	var pr struct {
		Number     int64
		User       actor
		State      string
		Merged     *bool
		Base, Head struct {
			Ref, SHA string
			Repo     struct{ ID int64 }
		}
	}
	path := fmt.Sprintf("/repos/%s/pulls/%d", m.identity.Repository, p.Number)
	if err := m.api.request(ctx, http.MethodGet, path, m.token, nil, &pr); err != nil {
		return false, err
	}
	if pr.Number != p.Number || pr.User.ID != m.identity.CoderID || pr.User.Type != "Bot" || pr.Base.Repo.ID != m.identity.RepositoryID || pr.Head.Repo.ID != m.identity.RepositoryID || pr.Base.Ref != p.Target || pr.Head.Ref != p.Branch || pr.Head.SHA != p.HeadSHA || pr.Merged == nil || pr.State != "closed" && pr.State != "open" || *pr.Merged && pr.State != "closed" {
		return false, ErrReviewUncertain
	}
	return *pr.Merged, nil
}

// VerifyMethod checks the repository for direct writes and the active target
// rule for queues. GitHub does not accept a method override on enqueue.
func (m *Merger) VerifyMethod(ctx context.Context, w platform.MergeWrite) error {
	if !w.Valid() || w.Identity != m.identity || m.token == "" || w.PullRequest.Target == "." || w.PullRequest.Target == ".." {
		return platform.ErrCredential
	}
	path := "/repos/" + m.identity.Repository
	var repo struct {
		ID     int64
		Squash bool `json:"allow_squash_merge"`
		Merge  bool `json:"allow_merge_commit"`
		Rebase bool `json:"allow_rebase_merge"`
	}
	if err := m.api.request(ctx, http.MethodGet, path, m.token, nil, &repo); err != nil {
		return err
	}
	if repo.ID != w.Identity.RepositoryID {
		return platform.ErrCredential
	}
	if !w.Queue {
		if w.Method == "merge" && repo.Merge || w.Method == "squash" && repo.Squash || w.Method == "rebase" && repo.Rebase {
			return nil
		}
		return ErrReviewUncertain
	}
	var rules []struct {
		Type       string
		Parameters struct {
			Method string `json:"merge_method"`
		}
	}
	var headers http.Header
	path += "/rules/branches/" + url.PathEscape(w.PullRequest.Target) + "?per_page=100"
	if err := m.api.requestWithHeaders(ctx, http.MethodGet, path, m.token, nil, &rules, &headers); err != nil {
		return err
	}
	if headers.Get("Link") != "" || len(rules) >= 100 {
		return ErrReviewUncertain
	}
	found := false
	for _, rule := range rules {
		if rule.Type == "" {
			return ErrReviewUncertain
		}
		if rule.Type == "merge_queue" {
			if found || rule.Parameters.Method != strings.ToUpper(w.Method) {
				return ErrReviewUncertain
			}
			found = true
		}
	}
	if !found {
		return ErrReviewUncertain
	}
	return nil
}

// Policy reads privileges as the Merger. A stacked pull request can enqueue
// additional changes, so even a matching head is insufficient for a stack.
func (m *Merger) Policy(ctx context.Context, p platform.PullRequest) (platform.MergePolicy, error) {
	var none platform.MergePolicy
	if m.token == "" || !m.identity.Valid() || p.Number <= 0 {
		return none, platform.ErrCredential
	}
	const query = `query($owner:String!,$name:String!,$number:Int!){
 repository(owner:$owner,name:$name){
 databaseId viewerPermission
 pullRequest(number:$number){
 number state isDraft headRefOid headRefName baseRefName baseRef{refUpdateRule{viewerCanPush}} headRepository{databaseId}
 author{... on Bot{databaseId}} mergeable mergeStateStatus viewerCanMergeAsAdmin
 isMergeQueueEnabled isInMergeQueue stack{id} autoMergeRequest{enabledAt}
 }}}`
	owner, name, _ := strings.Cut(m.identity.Repository, "/")
	body := map[string]any{"query": query, "variables": map[string]any{"owner": owner, "name": name, "number": p.Number}}
	var result struct {
		Errors []json.RawMessage
		Data   struct {
			Repository struct {
				DatabaseID       int64
				ViewerPermission string
				PullRequest      struct {
					Number                                                                   int64
					BaseRef                                                                  struct{ RefUpdateRule struct{ ViewerCanPush *bool } }
					State, HeadRefOID, HeadRefName, BaseRefName, Mergeable, MergeStateStatus string
					IsDraft, ViewerCanMergeAsAdmin, IsMergeQueueEnabled, IsInMergeQueue      *bool
					Stack, AutoMergeRequest                                                  json.RawMessage
					Author, HeadRepository                                                   struct{ DatabaseID int64 }
				}
			}
		}
	}
	if err := m.api.request(ctx, http.MethodPost, "/graphql", m.token, body, &result); err != nil {
		return none, err
	}
	repo := result.Data.Repository
	pr := repo.PullRequest
	if len(result.Errors) != 0 || repo.DatabaseID != m.identity.RepositoryID || repo.ViewerPermission != "WRITE" ||
		pr.BaseRef.RefUpdateRule.ViewerCanPush == nil || *pr.BaseRef.RefUpdateRule.ViewerCanPush || pr.Number != p.Number || pr.HeadRepository.DatabaseID != repo.DatabaseID || pr.Author.DatabaseID != m.identity.CoderID ||
		pr.HeadRefOID != p.HeadSHA || pr.HeadRefName != p.Branch || pr.BaseRefName != p.Target ||
		pr.State != "OPEN" || pr.IsDraft == nil || *pr.IsDraft || pr.Mergeable != "MERGEABLE" || pr.MergeStateStatus != "CLEAN" ||
		pr.ViewerCanMergeAsAdmin == nil || *pr.ViewerCanMergeAsAdmin || pr.IsMergeQueueEnabled == nil ||
		pr.IsInMergeQueue == nil || *pr.IsInMergeQueue || string(pr.Stack) != "null" || string(pr.AutoMergeRequest) != "null" {
		return none, ErrReviewUncertain
	}
	return platform.MergePolicy{Queue: *pr.IsMergeQueueEnabled}, nil
}
