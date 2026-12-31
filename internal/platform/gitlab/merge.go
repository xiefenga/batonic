package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/xiefenga/batonic/internal/platform"
)

const mergerRole = "Merger"

// Merger holds a verified project bot credential outside agent bindings.
type Merger struct {
	client   http.Client
	identity platform.MergeIdentity
	token    string
}

// String redacts credentials.
func (*Merger) String() string { return "GitLab Merger (redacted)" }

// GoString redacts credentials in diagnostics.
func (m *Merger) GoString() string { return m.String() }

// NewMerger verifies a dedicated Developer project bot with only API scope.
func NewMerger(ctx context.Context, id platform.MergeIdentity, p Project, token string) (*Merger, error) {
	if !id.Valid() || p.AllowHTTP || !p.ValidOrigin() || p.Host != id.Host || p.Repository != id.Repository {
		return nil, platform.ErrCredential
	}
	client, err := p.client()
	if err != nil {
		return nil, err
	}
	b, _, err := p.verify(ctx, client, mergerRole, token)
	if err != nil || b.ProjectID != id.RepositoryID || b.OwnerID != id.OwnerID || b.Bot.ID != id.MergerID {
		return nil, platform.ErrCredential
	}
	return &Merger{*client, id, token}, nil
}

// Submit requests a direct merge or admission to a native train.
// A successful response does not establish completion.
func (m *Merger) Submit(ctx context.Context, w platform.MergeWrite) (platform.MergeReceipt, error) {
	if w.Method == "rebase" || !w.Valid() || w.Identity != m.identity || m.token == "" {
		return platform.MergeReceipt{}, platform.ErrCredential
	}
	method, path := http.MethodPut, fmt.Sprintf("merge_requests/%d/merge", w.PullRequest.Number)
	if w.Queue {
		method, path = http.MethodPost, fmt.Sprintf("merge_trains/merge_requests/%d", w.PullRequest.Number)
	}
	endpoint := fmt.Sprintf("%s/api/v4/projects/%d/%s?sha=%s&squash=%t", m.identity.Host, m.identity.RepositoryID, path, w.PullRequest.HeadSHA, w.Method == "squash")

	var entry trainEntry
	r := Reader{client: m.client}
	if _, err := r.request(ctx, method, endpoint, m.token, &entry); err != nil {
		// Direct merge rejects a stale head. A queue conflict can instead
		// mean a request is already active, so retain its reservation.
		if !w.Queue && (errors.Is(err, readStatus(http.StatusConflict)) || errors.Is(err, readStatus(http.StatusMethodNotAllowed))) {
			return platform.MergeReceipt{Rejected: true}, nil
		}
		return platform.MergeReceipt{}, err
	}
	if !w.Queue {
		return platform.MergeReceipt{}, nil
	}
	return entry.receipt(m.identity.RepositoryID, w.PullRequest.Number), nil
}

type trainEntry struct {
	ID     int64
	Status string
	Change struct {
		IID       int64
		ProjectID int64 `json:"project_id"`
	} `json:"merge_request"`
}

func (e trainEntry) receipt(project, pr int64) platform.MergeReceipt {
	if e.ID <= 0 || e.Change.ProjectID != project || e.Change.IID != pr {
		return platform.MergeReceipt{}
	}
	return platform.MergeReceipt{ID: strconv.FormatInt(e.ID, 10), Queued: e.Status == "idle" || e.Status == "fresh" || e.Status == "stale" || e.Status == "merging"}
}

// QueueResult checks the exact train entry. A missing or replaced entry
// does not prove rejection and cannot authorize another submission.
func (m *Merger) QueueResult(ctx context.Context, pr int64, id string) (platform.MergeReceipt, error) {
	if id == "" || pr <= 0 || m.token == "" {
		return platform.MergeReceipt{}, platform.ErrCredential
	}
	endpoint := fmt.Sprintf("%s/api/v4/projects/%d/merge_trains/merge_requests/%d", m.identity.Host, m.identity.RepositoryID, pr)
	var entry trainEntry
	r := Reader{client: m.client}
	if _, err := r.request(ctx, http.MethodGet, endpoint, m.token, &entry); err != nil {
		return platform.MergeReceipt{}, err
	}
	result := entry.receipt(m.identity.RepositoryID, pr)
	if result.ID != id {
		return platform.MergeReceipt{}, nil
	}
	return result, nil
}

// ConfirmMerge checks the original MR independently of train membership.
func (m *Merger) ConfirmMerge(ctx context.Context, w platform.MergeWrite) (bool, error) {
	if !w.Valid() || w.Identity != m.identity || m.token == "" {
		return false, platform.ErrCredential
	}
	r := Reader{client: m.client, binding: Binding{ProjectID: m.identity.RepositoryID, Bot: Bot{ID: m.identity.CoderID}}}
	var mr mergeRequest
	endpoint := fmt.Sprintf("%s/api/v4/projects/%d/merge_requests/%d", m.identity.Host, m.identity.RepositoryID, w.PullRequest.Number)
	if _, err := r.request(ctx, http.MethodGet, endpoint, m.token, &mr); err != nil {
		return false, err
	}
	if !r.matches(mr, w.PullRequest) || mr.State != "merged" && mr.State != "opened" && mr.State != "closed" {
		return false, ErrPullRequestUncertain
	}
	return mr.State == "merged", nil
}

// VerifyMethod refuses project overrides that would change the confirmed
// operation. A GitLab rebase is not a single conditional merge operation.
func (m *Merger) VerifyMethod(ctx context.Context, w platform.MergeWrite) error {
	if !w.Valid() || w.Identity != m.identity || m.token == "" {
		return platform.ErrCredential
	}
	var project struct {
		ID     int64
		Squash string `json:"squash_option"`
		Method string `json:"merge_method"`
	}
	endpoint := fmt.Sprintf("%s/api/v4/projects/%d", m.identity.Host, m.identity.RepositoryID)
	r := Reader{client: m.client}
	if _, err := r.request(ctx, http.MethodGet, endpoint, m.token, &project); err != nil {
		return err
	}
	if project.ID != m.identity.RepositoryID {
		return platform.ErrCredential
	}
	optional := project.Squash == "default_off" || project.Squash == "default_on"
	if w.Method == "squash" && (optional || project.Squash == "always") {
		return nil
	}
	if w.Method == "merge" && project.Method == "merge" && (optional || project.Squash == "never") {
		return nil
	}
	return ErrPullRequestUncertain
}

// VerifyMerger authenticates only a dedicated HTTPS project access token.
func (p Project) VerifyMerger(ctx context.Context, token string) (Binding, error) {
	if p.AllowHTTP || !p.ValidOrigin() {
		return Binding{}, platform.ErrCredential
	}
	client, err := p.client()
	if err != nil {
		return Binding{}, err
	}
	b, _, err := p.verify(ctx, client, mergerRole, token)
	return b, err
}

// Policy requires the current project bot's merge permission, project train
// settings and GitLab's own discussion and detailed mergeability signals.
func (m *Merger) Policy(ctx context.Context, p platform.PullRequest) (platform.MergePolicy, error) {
	var none platform.MergePolicy
	if m.token == "" || !m.identity.Valid() || p.Number <= 0 {
		return none, platform.ErrCredential
	}
	r := Reader{client: m.client, binding: Binding{ProjectID: m.identity.RepositoryID, Bot: Bot{ID: m.identity.CoderID}}}
	endpoint := fmt.Sprintf("%s/api/v4/projects/%d", m.identity.Host, m.identity.RepositoryID)
	var project struct {
		ID       int64
		Trains   *bool `json:"merge_trains_enabled"`
		Pipeline *bool `json:"only_allow_merge_if_pipeline_succeeds"`
	}
	if _, err := r.request(ctx, http.MethodGet, endpoint, m.token, &project); err != nil {
		return none, err
	}
	if project.ID != m.identity.RepositoryID || project.Trains == nil || project.Pipeline == nil {
		return none, ErrPullRequestUncertain
	}
	var branch struct {
		Name      string
		Protected bool
		CanPush   *bool `json:"can_push"`
	}
	if p.Target == "." || p.Target == ".." || p.Target == "" {
		return none, ErrPullRequestUncertain
	}
	if _, err := r.request(ctx, http.MethodGet, endpoint+"/repository/branches/"+url.PathEscape(p.Target), m.token, &branch); err != nil {
		return none, err
	}
	if branch.Name != p.Target || !branch.Protected || branch.CanPush == nil || *branch.CanPush {
		return none, ErrPullRequestUncertain
	}
	var mr struct {
		mergeRequest
		Draft       *bool
		Discussions *bool `json:"blocking_discussions_resolved"`
		Auto        *bool `json:"merge_when_pipeline_succeeds"`
		User        struct {
			CanMerge bool `json:"can_merge"`
		}
	}
	if _, err := r.request(ctx, http.MethodGet, fmt.Sprintf("%s/merge_requests/%d", endpoint, p.Number), m.token, &mr); err != nil {
		return none, err
	}
	if !r.matches(mr.mergeRequest, p) || mr.State != "opened" || mr.Draft == nil || *mr.Draft || mr.HasConflicts == nil || *mr.HasConflicts || mr.DetailedStatus != "mergeable" || mr.Discussions == nil || !*mr.Discussions || mr.Auto == nil || *mr.Auto || !mr.User.CanMerge {
		return none, ErrPullRequestUncertain
	}
	return platform.MergePolicy{Queue: *project.Trains, RequirePipeline: *project.Pipeline}, nil
}
