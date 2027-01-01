package daemon

import (
	"context"
	"errors"
	"os"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
	"github.com/xiefenga/batonic/internal/workspace"
)

// Preserve a timed-out startup only after cleanup has confirmed exit.
// Cancellation must not turn a permission block into a resumable run.
func interrupted(ctx context.Context, reason string) bool {
	if ctx.Err() == nil || reason == terminationUnconfirmed || workflow.WriteStopped(reason) {
		return false
	}
	return !errors.Is(ctx.Err(), context.DeadlineExceeded) || !store.StartupFailure(reason)
}

// A controlled stop can retain a failed launch or session reason only after
// FinishStopped verifies the owning supervisor's exit certificate.
func controlledReason(reason, original string, beforeLaunch bool) string {
	if !beforeLaunch && store.StartupFailure(original) && original != store.StartupFetch {
		return original
	}
	return reason
}

// Startup reasons are positive evidence, never inferred from a zero counter.
// Close errors override them before the run can be persisted.
func startupReason(err error, opening, restoring bool) string {
	if why := stopReason(err); why != "agent" {
		return why
	}
	if errors.Is(err, errBaselineFetch) {
		return store.StartupFetch
	}
	if restoring {
		if opening {
			return store.StartupResumeSession
		}
		return store.StartupResumeLaunch
	}
	if opening {
		return store.StartupSession
	}
	return store.StartupLaunch
}

func (d dispatcher) registered(ctx context.Context) bool {
	if d.lab != nil {
		p, err := d.db.FindGitLab(ctx, d.p.Path)
		return err == nil && p == d.lab.project
	}
	p, err := d.db.Find(ctx, d.p.Path)
	return err == nil && githubProject(p) == d.p && (d.registration == nil || *d.registration == p)
}

func (d dispatcher) unprompted(t store.Task, p store.Recovery) bool {
	if t.Turns != 0 || t.SessionID == "" || !p.Exited || p.Observed || p.PullRequest != t.PullRequest {
		return false
	}
	if t.PullRequest == 0 {
		return p.Role == "Coder" && t.Agent == d.cfg.Coding.Agent && p.Baseline == t.BaselineSHA && (p.Purpose == "implementation" || p.Purpose == "retry_coding")
	}
	if p.Baseline != t.HeadSHA {
		return false
	}
	// A resume_repair inherits an earlier prompt even when this run has
	// zero turns. Only its scoped repair continuation can resume it.
	if p.Purpose == "repair" || p.Purpose == "retry_repair" {
		return p.Role == "Coder" && t.Agent == d.cfg.Coding.Agent && t.RunWorkspace == t.Workspace
	}
	return p.Role == "Reviewer" && !t.Reviewed && t.Agent == d.cfg.Review.Agent && (p.Purpose == "review" || p.Purpose == "retry_review" || p.Purpose == "retry_fresh_review")
}

func (d dispatcher) retryStartup(ctx context.Context, number int64, r Resume, attempt int) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	t, err := d.db.Task(ctx, d.p.ID, number)
	if err != nil || t.Version != r.Version || t.RunID != r.Run || t.Phase != "Blocked" ||
		t.Turns != 0 || t.Paused || t.Cancelled || t.CoderID != d.p.CoderID || !d.registered(ctx) {
		return Result{}, store.ErrStale
	}
	if r.Session {
		p, err := d.db.Recovery(ctx, t)
		if err != nil || r.Coding || r.Repair || t.Reason != "interrupted" || !d.unprompted(t, p) {
			return Result{}, store.ErrStale
		}
		r.Coding, r.Repair = t.PullRequest == 0, p.IsRepair()
	} else if t.SessionID != "" || (!store.StartupFailure(t.Reason) && (!r.Repair || t.Reason != "session")) {
		return Result{}, store.ErrStale
	}
	if r.Repair {
		if r.Coding || t.PullRequest <= 0 || t.HeadSHA != r.SHA || t.Agent != d.cfg.Coding.Agent || t.Grant == "" && t.RepairRounds >= d.cfg.Repair.MaxRounds {
			return Result{}, store.ErrStale
		}
		f, why := d.plan(ctx, t, workflow.Repair, d.cfg.CI.Mode != "disabled" && t.CIState == "failed")
		if why != "" || f.prior == nil || f.path != t.RunWorkspace {
			return Result{}, store.ErrStale
		}
		// GitLab must consult the current revision's review receipt even
		// though the failed run left the task blocked.
		observed := t
		observed.Phase = "Repairing"
		if t.Grant != "" {
			if err := d.checkGrant(ctx, t); err != nil {
				return Result{}, err
			}
			if !f.clean(ctx, t) {
				return Result{}, store.ErrStale
			}
		} else if _, why = d.beforeTurn(ctx, observed, &f); why != "" || !d.registered(ctx) {
			return Result{}, store.ErrStale
		}
		active, err := d.reserveStartup(ctx, t, r, f.prior)
		if err != nil {
			return Result{}, err
		}
		f.prepared = true
		next, err := d.finishFollowup(ctx, active, f)
		return result(next), err
	}
	if r.Coding {
		if t.PullRequest != 0 || r.SHA != t.BaselineSHA || t.Agent != d.cfg.Coding.Agent {
			return Result{}, store.ErrStale
		}
		if t.Reason == store.StartupFetch {
			return d.retryFetch(ctx, t)
		}
		return d.retryImplementation(ctx, t, r, attempt)
	}
	if t.PullRequest <= 0 || t.Reviewed || r.SHA != t.HeadSHA || t.Agent != d.cfg.Review.Agent {
		return Result{}, store.ErrStale
	}
	f, why := d.plan(ctx, t, workflow.Review, false)
	if why != "" || f.path != t.RunWorkspace || !f.clean(ctx, t) {
		return Result{}, store.ErrStale
	}
	observed := t
	if d.lab == nil {
		// Recheck GitHub issue linkage even at an unchanged target.
		observed.Phase = "RunningReview"
	}
	if _, why := d.beforeTurn(ctx, observed, &f); why != "" || !d.registered(ctx) {
		return Result{}, store.ErrStale
	}
	if d.lab != nil {
		id, err := d.lab.retryRevision(ctx, t)
		if err != nil {
			return Result{}, store.ErrStale
		}
		d.lab.retryMR = id
	}
	if r.Session {
		f.prior = savedReference(t, agent.Reviewer)
	}
	active, err := d.reserveStartup(ctx, t, r, f.prior)
	if err != nil {
		return Result{}, err
	}
	// The failed launch already prepared this exact detached head.
	f.prepared = true
	next, err := d.finishFollowup(ctx, active, f)
	return result(next), err
}

func savedReference(t store.Task, role agent.Role) *agent.Reference {
	return &agent.Reference{Agent: t.Agent, Role: role, Workspace: t.RunWorkspace, ID: t.SessionID, Options: t.Options}
}

func (d dispatcher) reserveStartup(ctx context.Context, t store.Task, r Resume, ref *agent.Reference) (store.Task, error) {
	if !d.compatible(ctx, t) {
		return store.Task{}, store.ErrStale
	}
	if r.Session {
		return d.db.ResumeSession(ctx, t)
	}
	var prior store.Session
	if ref != nil {
		prior = store.Session{ID: ref.ID, Agent: ref.Agent, Workspace: ref.Workspace, Options: ref.Options}
	}
	if r.Repair {
		return d.db.RetryRepair(ctx, t, prior)
	}
	return d.db.RetryStartup(ctx, t, r.Coding, prior)
}

func (d dispatcher) retryImplementation(ctx context.Context, t store.Task, r Resume, attempt int) (Result, error) {
	tree := d.tree(t.Issue)
	path, err := tree.CodingPath(ctx, t.BaselineSHA)
	if err != nil || path != t.Workspace {
		return Result{}, store.ErrStale
	}
	// Only a launch failure may predate FetchBaseline. Existing trees must
	// already be clean, detached and owned by this managed repository.
	if _, err := os.Lstat(path); err == nil {
		if tree.Verify(ctx, path, workspace.Revision{SHA: t.BaselineSHA}) != nil {
			return Result{}, store.ErrStale
		}
	} else if !errors.Is(err, os.ErrNotExist) || t.Reason != store.StartupLaunch {
		return Result{}, store.ErrStale
	}
	i, err := d.source.RecheckIssue(ctx, d.p.Repository, t.Issue, d.labels())
	if err != nil || i.Number != t.Issue || !i.Eligible {
		return Result{}, store.ErrStale
	}
	// Neither a failed launch nor an unprompted session has started coding.
	// Report a wait without consuming the explicit, version-bound retry.
	reason, lookupErr := d.dependencyWait(ctx, i, t.Target)
	if platform.Retryable(lookupErr) && attempt < d.cfg.Execution.MaxRetries {
		return Result{}, retryRead{"dependencies", lookupErr}
	}
	if reason != "" {
		return Result{Issue: t.Issue, Phase: "Waiting", Reason: reason}, nil
	}
	if _, err := d.publication(ctx, t, &i); err != nil {
		var wait dependencyHold
		if errors.As(err, &wait) {
			return Result{Issue: t.Issue, Phase: "Waiting", Reason: string(wait)}, nil
		}
		return Result{}, store.ErrStale
	}
	pr, err := d.source.DiscoverPullRequest(ctx, d.p.Repository, t.Issue, t.Target, "", "")
	if err != nil || pr != nil || !d.registered(ctx) {
		return Result{}, store.ErrStale
	}
	messages, err := d.codingPrompt(t.Issue, t.Target)
	if err != nil {
		return Result{}, err
	}
	var prior *agent.Reference
	if r.Session {
		prior = savedReference(t, agent.Coder)
	}
	t.IssueDigest = issueDigest(i)
	active, err := d.reserveStartup(ctx, t, r, prior)
	if err != nil {
		return Result{}, err
	}
	outcome := d.code(ctx, i, &active, messages, prior)
	return d.finishCoding(ctx, active, outcome)
}

type dependencyHold string

func (w dependencyHold) Error() string { return string(w) }

type fetchVerifier interface {
	VerifyCoder(context.Context) error
	CheckFetchWork(context.Context, string, int64, string, string, string) error
	VerifyFetchAdvance(context.Context, string, string, string) error
}

func (d dispatcher) fetchTip(ctx context.Context, i platform.Issue, expected string) (string, error) {
	target, err := d.codingTarget(ctx, i)
	if err != nil {
		return "", err
	}
	if target != expected {
		return "", store.ErrStale
	}
	return d.source.BranchSHA(ctx, d.p.Repository, target)
}

// The caller supplies only the failed revision. Pin the provider's tip and
// require the same evidence again after the atomic writer reservation.
func (d dispatcher) retryFetch(ctx context.Context, t store.Task) (Result, error) {
	if d.fetchTime().UnixNano() < t.FetchProviderUntil {
		return Result{}, store.ErrStale
	}
	i, err := d.source.RecheckIssue(ctx, d.p.Repository, t.Issue, d.labels())
	if err != nil || !i.Eligible || i.Number != t.Issue {
		return Result{}, fetchReadError(err)
	}
	tip, err := d.fetchTip(ctx, i, t.Target)
	if err != nil {
		return Result{}, fetchReadError(err)
	}
	messages, err := d.codingPrompt(t.Issue, t.Target)
	if err != nil {
		return Result{}, err
	}
	candidate := t
	candidate.BaselineSHA = tip
	if err := d.fetchReady(ctx, candidate, i, t.BaselineSHA); err != nil {
		var wait dependencyHold
		if errors.As(err, &wait) {
			return Result{Issue: t.Issue, Phase: "Waiting", Reason: string(wait)}, nil
		}
		return Result{}, err
	}
	t.IssueDigest = issueDigest(i)
	active, err := d.observations.commit(func() (store.Task, error) { return d.db.RetryFetch(ctx, t, tip) })
	if err != nil {
		return Result{}, err
	}
	if err := d.fetchReady(ctx, active, i, t.BaselineSHA); err != nil {
		// No fetch or ACP process started on this reservation.
		var wait dependencyHold
		if errors.As(err, &wait) {
			saved, err := d.finishCoding(ctx, active, store.Outcome{Reason: store.StartupFetch, BeforeLaunch: true, FetchDeferred: true})
			if err == nil && saved.Reason == store.StartupFetch {
				saved.Phase, saved.Reason = "Waiting", string(wait)
			}
			return saved, err
		}
		if platform.Retryable(err) && ctx.Err() == nil {
			return d.finishCoding(ctx, active, store.Outcome{Reason: store.StartupFetch, BeforeLaunch: true, FetchCategory: "transport", FetchDue: d.fetchDeadline(active.FetchAttempt, err), FetchProviderUntil: providerUntil(err)})
		}
		return d.finishCoding(ctx, active, store.Outcome{Reason: "uncertain", BeforeLaunch: true})
	}
	out := d.code(ctx, i, &active, messages, nil)
	return d.finishCoding(ctx, active, out)
}

func fetchReadError(err error) error {
	var wait dependencyHold
	if platform.Retryable(err) || errors.As(err, &wait) {
		return err
	}
	return store.ErrStale
}

func (d dispatcher) fetchReady(ctx context.Context, t store.Task, i platform.Issue, from string) error {
	verifier, ok := d.source.(fetchVerifier)
	if !ok {
		return store.ErrStale
	}
	if err := verifier.VerifyCoder(ctx); err != nil {
		return fetchReadError(err)
	}
	if t.BaselineSHA != from {
		if err := verifier.VerifyFetchAdvance(ctx, d.p.Repository, from, t.BaselineSHA); err != nil {
			return fetchReadError(err)
		}
	}
	// Dependency reads share the fetch budget. A confirmed wait before
	// reservation leaves the version-bound retry intact for the next poll.
	reason, lookupErr := d.dependencyWait(ctx, i, t.Target)
	if lookupErr != nil {
		return fetchReadError(lookupErr)
	}
	if reason != "" {
		return dependencyHold(reason)
	}
	// A transient read after reservation can leave the effective baseline
	// advanced even though no Coder started. Cover the entire interval again.
	if err := verifier.CheckFetchWork(ctx, d.p.Repository, t.Issue, t.Target, t.InitialSHA, t.BaselineSHA); err != nil {
		return fetchReadError(err)
	}
	if _, err := d.publicationAt(ctx, t, &i, t.BaselineSHA); err != nil || !d.compatible(ctx, t) {
		return fetchReadError(err)
	}
	tree := d.tree(t.Issue)
	path, err := tree.CodingPath(ctx, t.BaselineSHA)
	if err != nil || path != t.Workspace || path != t.RunWorkspace {
		return store.ErrStale
	}
	_, err = os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && (from == t.BaselineSHA || tree.CodingAbsent(ctx, t.BaselineSHA)) {
		return nil
	}
	if err == nil && from == t.BaselineSHA && tree.Verify(ctx, path, workspace.Revision{SHA: from}) == nil {
		return nil
	}
	return store.ErrStale
}
