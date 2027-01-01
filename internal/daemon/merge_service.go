package daemon

import (
	"context"
	"crypto/sha256"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

// MergeAuthorization re-reads trusted user policy for a single action.
// The caller must check the requested mode on each invocation.
type MergeAuthorization func(context.Context, store.Task) (method string, allowed bool)

type registeredMerger interface {
	MergeWriter
	Policy(context.Context, platform.PullRequest) (platform.MergePolicy, error)
	ConfirmMerge(context.Context, platform.MergeWrite) (bool, error)
	QueueResult(context.Context, int64, string) (platform.MergeReceipt, error)
}

// NewMergeService builds a per-request daemon service. A nil authorization
// callback allows only inspection and reconciliation, never a submission.
func NewMergeService(ctx context.Context, db *store.Store, home string, projectID int64, authorize MergeAuthorization) (MergeService, error) {
	var none MergeService
	if db == nil || projectID <= 0 {
		return none, store.ErrStale
	}
	b, err := db.Merger(ctx, projectID)
	if err != nil {
		return none, mergeRefusal("register a dedicated Merger for this project")
	}
	path, err := db.MergeProjectPath(ctx, projectID)
	if err != nil {
		return none, store.ErrStale
	}
	var id platform.MergeIdentity
	var client registeredMerger
	var gh store.Project
	var lab store.GitLabProject
	if b.AppID > 0 {
		gh, err = db.Find(ctx, path)
		if err != nil || gh.ID != projectID || b.AppID == gh.Coder.AppID || b.AppID == gh.Reviewer.AppID || b.InstallationID == gh.Coder.InstallationID || b.InstallationID == gh.Reviewer.InstallationID {
			return none, store.ErrStale
		}
		id = platform.MergeIdentity{Host: gh.Host, Repository: gh.Repository, RepositoryID: gh.RepositoryID, OwnerID: gh.OwnerID, CoderID: gh.Coder.BotID, ReviewerID: gh.Reviewer.BotID, MergerID: b.BotID}
	} else {
		lab, err = db.FindGitLab(ctx, path)
		if err != nil || lab.ID != projectID || b.InstallationID != 0 {
			return none, store.ErrStale
		}
		id = platform.MergeIdentity{Host: lab.Host, Repository: lab.Repository, RepositoryID: lab.ProjectID, OwnerID: lab.OwnerID, CoderID: lab.Coder.ID, ReviewerID: lab.Reviewer.ID, MergerID: b.BotID}
	}
	if !id.Valid() {
		return none, store.ErrStale
	}
	key := mergerKey(id, b)
	secret, err := key.Get()
	if err != nil {
		return none, mergeRefusal("unlock the Merger credential or register it again")
	}
	defer clear(secret)
	fingerprint := sha256.Sum256(secret)
	if b.AppID > 0 {
		client, err = github.NewMerger(ctx, id, github.Binding{Host: id.Host, Role: "Merger", OwnerID: id.OwnerID, AppID: b.AppID, BotID: b.BotID, InstallationID: b.InstallationID, RepositoryID: id.RepositoryID}, secret)
	} else {
		client, err = gitlab.NewMerger(ctx, id, lab.Project, string(secret))
	}
	if err != nil {
		return none, mergeRefusal("verify the dedicated Merger identity and permissions")
	}
	service := MergeService{Store: db, Identity: id, reader: client, generation: b.Generation}
	if authorize == nil {
		return service, nil
	}
	service.Writer = client
	service.Observe = func(ctx context.Context, t store.Task) (workflow.MergeEvidence, error) {
		var empty workflow.MergeEvidence
		if t.ProjectID != projectID {
			return empty, store.ErrStale
		}
		cfg, err := config.Load(home, projectID)
		if err != nil {
			return empty, err
		}
		var d dispatcher
		if b.AppID > 0 {
			d, err = githubDispatcher(db, gh, home, cfg, nil, nil)
		} else {
			d, err = gitLabDispatcher(ctx, db, lab, home, cfg)
		}
		if err != nil {
			return empty, err
		}
		if !d.registered(ctx) {
			return empty, store.ErrStale
		}
		e, err := d.mergeEvidence(ctx, t, workflow.MergeEvidence{Identity: id, Change: labPull(t), Authorized: true})
		if err != nil {
			return empty, err
		}
		policy, err := client.Policy(ctx, e.Change)
		if err != nil {
			return empty, mergeRefusal("verify the open change, Merger permissions, target rules and native queue support")
		}
		e.OpenNonDraft = true
		e.RequirementsVerified = true
		e.QueuePolicyKnown = true
		e.ConditionalDirect = !policy.Queue
		e.QueueRequired, e.ConditionalQueue = policy.Queue, policy.Queue
		if policy.RequirePipeline && !e.PipelinePassed {
			e.RequiredChecksSatisfied = false
		}
		e.WriterIdle, err = db.MergeIdle(ctx, t.ID)
		if err != nil {
			return empty, err
		}
		method, allowed := authorize(ctx, t)
		e.Method = method
		e.Authorized = e.Authorized && allowed
		return e, nil
	}
	service.credentialCurrent = func(ctx context.Context) bool {
		current, err := db.Merger(ctx, projectID)
		if err != nil || current != b {
			return false
		}
		data, err := key.Get()
		defer clear(data)
		return err == nil && sha256.Sum256(data) == fingerprint
	}
	service.current = func(ctx context.Context, t store.Task, w platform.MergeWrite) bool {
		enabled, err := db.Enabled(ctx)
		if err != nil || enabled[projectID] != path || !service.credentialCurrent(ctx) {
			return false
		}
		method, ok := authorize(ctx, t)
		if method == "" {
			method = "squash"
		}
		return ok && method == w.Method
	}
	return service, nil
}
