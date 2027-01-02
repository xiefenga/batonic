package daemon

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/credential"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workspace"
)

// PollGitLab runs the same foreground dispatcher with project-token identities.
func PollGitLab(ctx context.Context, db *store.Store, p store.GitLabProject, home string, cfg config.Settings, number int64, resume Resume) ([]Result, error) {
	d, err := gitLabDispatcher(ctx, db, p, home, cfg)
	if err != nil {
		return nil, err
	}
	return d.run(ctx, number, resume)
}

type gitLabSource struct {
	*gitlab.Reader
	launch  func(dispatcher, context.Context, store.Task, string, string) (coder, error)
	project store.GitLabProject
	db      *store.Store
	// Only the current serialized review may use in-memory approval evidence.
	review                     *gitlab.ReviewSession
	guard                      *turnGuard
	run                        int64
	freshRun, freshMR, retryMR int64
	requireWithdrawal          bool
}

func gitLabDispatcher(ctx context.Context, db *store.Store, p store.GitLabProject, home string, cfg config.Settings) (dispatcher, error) {
	token, err := labCredential(ctx, p, "Coder")
	if err != nil {
		return dispatcher{}, err
	}
	b, warnings, err := p.Verify(ctx, "Coder", token)
	if err != nil || b != p.Binding("Coder") || len(warnings) > 0 {
		return dispatcher{}, errors.New("verify GitLab Coder and protection")
	}
	reader, err := gitlab.NewReader(b, token, cfg.GitLab.Trigger.Labels...)
	if err != nil {
		return dispatcher{}, err
	}
	lab := &gitLabSource{launch: dispatcher.launchGitLab, Reader: reader, project: p, db: db}
	d := dispatcher{lab: lab, db: db, home: home, cfg: cfg, source: lab, p: gitLabProject(p)}
	d.credentials = tokenCheck(ctx, p, "Coder", token)
	return d, nil
}

func gitLabProject(p store.GitLabProject) project {
	return project{
		Local: p.Identity.Local(), ID: p.ID, Path: p.Path, Host: p.Host, Repository: p.Repository, RepositoryID: p.ProjectID,
		CoderID: p.Coder.ID, ReviewerID: p.Reviewer.ID}
}

func labCredential(ctx context.Context, p store.GitLabProject, role string) (string, error) {
	if p.Personal {
		if role != "Coder" || !p.ValidOrigin() {
			return "", agent.ErrAuthentication
		}
		return credential.LoginToken(ctx, "glab", strings.SplitN(p.Host, "://", 2)[1])
	}
	return p.Token(role).Get()
}
func tokenCheck(parent context.Context, p store.GitLabProject, role, token string) func() bool {
	return func() bool {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
		defer cancel()
		current, err := labCredential(ctx, p, role)
		return err == nil && token == current
	}
}

func (s *gitLabSource) PollIssues(ctx context.Context, _ string, labels []string) ([]platform.Issue, error) {
	return s.Reader.PollIssues(ctx, labels)
}

func (s *gitLabSource) RecheckIssue(ctx context.Context, _ string, number int64, labels []string) (platform.Issue, error) {
	return s.Reader.RecheckIssue(ctx, number, labels)
}

func (s *gitLabSource) DiscoverPullRequest(ctx context.Context, _ string, number int64, target, branch, sha string) (*platform.PullRequest, error) {
	return s.Reader.DiscoverPullRequest(ctx, number, target, branch, sha)
}

func (s *gitLabSource) RecoverPullRequest(ctx context.Context, _ string, number int64, target, branch, sha string) (*platform.PullRequest, error) {
	return s.Reader.RecoverPullRequest(ctx, number, target, branch, sha)
}

func labPull(t store.Task) platform.PullRequest {
	return platform.PullRequest{Number: t.PullRequest, Branch: t.Branch, Target: t.Target, HeadSHA: t.HeadSHA}
}

// Pin linked MRs to the last target verified before publication.
func (s *gitLabSource) pinnedRevision(ctx context.Context, t store.Task, p platform.PullRequest, reviewer int64) (platform.Revision, int64, error) {
	r, id, err := s.Revision(ctx, p, t.Issue, reviewer)
	if err == nil && !r.Closed && !r.Merged {
		// Invalidate display evidence on every observed target move. Only
		// normalize the dispatch base when the live tip matches the pin.
		r.TargetSHA = r.BaseSHA
		var tip string
		tip, err = s.db.GitHubTarget(ctx, t)
		if err == nil && r.BaseSHA != tip && r.Conflict && !t.Paused && !t.Cancelled {
			if err = s.VerifyAdvance(ctx, tip, r.BaseSHA); err == nil {
				err = s.db.AdvanceGitHubTarget(ctx, t, tip, r.BaseSHA)
				tip = r.BaseSHA
			}
		}
		if err == nil && r.BaseSHA == tip {
			r.BaseSHA = t.BaselineSHA
		} else if err == nil && r.BaseSHA == t.BaselineSHA {
			err = platform.ErrTargetChanged
		}
	}
	return r, id, err
}

func (s *gitLabSource) revision(ctx context.Context, t store.Task) (platform.Revision, error) {
	p := labPull(t)
	r, id, err := s.pinnedRevision(ctx, t, p, s.project.Reviewer.ID)
	if err != nil || r.Closed || r.Merged {
		return r, err
	}
	if s.project.Identity.Local() {
		if t.Phase == "RunningReview" || t.Phase == "Blocked" && t.Reason == "review_missing" {
			r.OwnerInputs, err = s.OwnerInputs(ctx, p)
		}
		return r, err
	}
	reviewer := s.project.Reviewer.ID
	round := gitlab.ReviewRound{HeadSHA: t.HeadSHA, Number: int(t.RunID)}
	var evidence gitlab.ReviewEvidence
	switch {
	case (r.Conflict || t.Phase == "Blocked") && t.ReviewSHA != t.HeadSHA:
		evidence, err = s.ReadReview(ctx, p, id, reviewer, round, false, r.Conflict)
	case t.Phase == "RunningReview" && !r.Conflict && s.run == t.RunID && s.review != nil:
		evidence, err = s.review.Observe(ctx)
	case t.ReviewSHA == t.HeadSHA:
		var run int64
		var approved bool
		run, approved, err = s.db.ReviewReceipt(ctx, t, id, reviewer)
		round.Number = int(run)
		if err == nil {
			evidence, err = s.ReadReview(ctx, p, id, reviewer, round, approved, r.Conflict)
		}
	default:
		// A new revision must start a fresh round, even with a retained approval.
		return r, nil
	}
	if err != nil {
		return r, err
	}
	r.OwnerInputs = evidence.OwnerInputs
	r.ReviewObserved = evidence.Observed == round
	r.Verdict = evidence.Verdict(round, reviewer)
	r.Evidence = platform.EvidenceDigest(id, evidence)
	r.OpenThreads = len(evidence.Notes)
	if !r.Conflict && r.Verdict == "APPROVED" && t.Phase == "RunningReview" && s.run == t.RunID && s.review != nil {
		err = s.db.RecordApproval(ctx, t, id, reviewer)
	}
	return r, err
}

func (d dispatcher) launchGitLab(ctx context.Context, t store.Task, purpose, path string) (coder, error) {
	env, err := d.gitLabEnv(ctx, t, purpose, path)
	if err != nil {
		return nil, err
	}
	return d.lab.guard.d.startAgent(ctx, t, purpose, path, env, env.Env, func(dir, ref string) error { return env.Fetch(ctx, dir, t.Target, ref) })
}

var errLateVerdict = errors.New("review verdict arrived before launch")

var errReviewPreparation = errors.New("cannot verify GitLab review preparation")

// This applies only before review preparation can withdraw approval.
func gitLabSetupError(ctx context.Context, failure error) error {
	if ctx.Err() != nil {
		return errors.Join(errBeforeLaunch, ctx.Err())
	}
	return failure
}

func (d dispatcher) gitLabEnv(ctx context.Context, t store.Task, purpose, path string) (*gitlab.ProcessEnv, error) {
	p := d.lab.project
	role := "Coder"
	if purpose == "review" {
		role = "Reviewer"
	}
	if purpose != "implement" && workspace.CheckRemoteProxies(ctx, path) != nil {
		return nil, gitLabSetupError(ctx, errWorkspace)
	}
	token, err := labCredential(ctx, p, role)
	if err != nil {
		return nil, errors.Join(errBeforeLaunch, err)
	}
	valid := tokenCheck(ctx, p, role, token)
	if role == "Reviewer" {
		coderCurrent := d.credentials
		d.credentials = func() bool { return coderCurrent() && valid() }
		d.lab.guard.d.credentials = d.credentials
	}
	if !d.credentials() {
		return nil, gitLabSetupError(ctx, agent.ErrAuthentication)
	}
	b := p.Binding(role)
	var session *gitlab.ReviewSession
	if role == "Reviewer" {
		current, warnings, err := p.Verify(ctx, role, token)
		if err != nil || current != b || len(warnings) > 0 || !d.authorized(ctx, t) {
			return nil, gitLabSetupError(ctx, agent.ErrAuthentication)
		}
		var expected int64
		if t.RunID == d.lab.freshRun {
			expected, err = d.lab.freshRevision(ctx, t)
			if err != nil || expected != d.lab.freshMR {
				return nil, gitLabSetupError(ctx, gitlab.ErrPullRequestUncertain)
			}
			now, err := d.db.Task(ctx, p.ID, t.Issue)
			if err != nil || now.Version != t.Version || now.RunID != t.RunID || now.Paused || now.Cancelled {
				return nil, gitLabSetupError(ctx, store.ErrStale)
			}
		} else {
			r, err := d.revision(ctx, t)
			if err != nil || strings.EqualFold(r.IssueState, "closed") || r.Merged || r.Closed || r.Conflict || r.BaseSHA != t.BaselineSHA || r.HeadSHA != t.HeadSHA {
				return nil, gitLabSetupError(ctx, gitlab.ErrPullRequestUncertain)
			}
			if t.Reviewed && formalVerdict(r) {
				return nil, gitLabSetupError(ctx, errLateVerdict)
			}
			if r.Verdict != "" {
				return nil, gitLabSetupError(ctx, gitlab.ErrPullRequestUncertain)
			}
		}
		if !d.authorized(ctx, t) || !d.active(ctx, t) || !d.compatible(ctx, t) {
			return nil, gitLabSetupError(ctx, agent.ErrAuthentication)
		}
		round := gitlab.ReviewRound{HeadSHA: t.HeadSHA, Number: int(t.RunID)}
		if d.lab.retryMR != 0 {
			session, err = d.lab.RetryReviewAt(ctx, labPull(t), round, b, token, d.lab.retryMR)
		} else {
			session, err = d.lab.PrepareReviewAt(ctx, labPull(t), round, b, token, true, expected)
		}
		if errors.Is(err, gitlab.ErrPreparationCancelled) {
			return nil, gitLabSetupError(ctx, errReviewPreparation)
		}
		if err != nil {
			return nil, errReviewPreparation
		}
		if expected != 0 && !session.PreparedReadOnly() {
			if err := d.db.ConfirmWithdrawal(ctx, t, b.Bot.ID); err != nil {
				return nil, errReviewPreparation
			}
		}
		d.lab.review, d.lab.run = session, t.RunID
	}
	// The proxy starts before session initialization. Permit writes only
	// after the dispatcher has durably reserved a turn for this exact run.
	guard := d.lab.guard
	authorize := func(request context.Context) bool {
		if ctx.Err() != nil {
			return false
		}
		return t.SyncTarget == "" && guard.allowToken(request)
	}
	scope := gitlab.RunScope{Purpose: purpose, PullRequest: t.PullRequest, Review: session, Authorize: authorize}
	if session != nil {
		scope.Submission = guard.beginSubmission
		scope.Discussion = guard.beginDiscussion
	}
	env, err := b.ManagedProcess(ctx, token, p.AuthorName, p.AuthorEmail, environment(d.cfg.Agents[t.Agent].Env), scope)
	// Reviewer setup may already have changed remote approval state.
	if err != nil && (role == "Coder" || session.PreparedReadOnly()) {
		return nil, errors.Join(errBeforeLaunch, err)
	}
	return env, err
}

// freshRevision permits a retained approval only for withdrawal. Check
// independent blocking signals before authorizing any remote mutation.
func (s *gitLabSource) freshRevision(ctx context.Context, t store.Task) (int64, error) {
	return s.checkRevision(ctx, t, true)
}

func (s *gitLabSource) retryRevision(ctx context.Context, t store.Task) (int64, error) {
	return s.checkRevision(ctx, t, false)
}

func (s *gitLabSource) checkRevision(ctx context.Context, t store.Task, allowRetained bool) (int64, error) {
	p := labPull(t)
	reviewer := s.project.Reviewer.ID
	r, id, err := s.pinnedRevision(ctx, t, p, reviewer)
	if err != nil || strings.EqualFold(r.IssueState, "closed") || r.Merged || r.Closed || r.Conflict || r.BaseSHA != t.BaselineSHA || r.HeadSHA != t.HeadSHA {
		return 0, gitlab.ErrPullRequestUncertain
	}
	if s.project.Identity.Local() {
		verdict, _, err := s.db.LocalReview(ctx, t)
		if err != nil || verdict != "" {
			return 0, gitlab.ErrPullRequestUncertain
		}
		return id, nil
	}
	round := gitlab.ReviewRound{HeadSHA: t.HeadSHA, Number: int(t.RunID)}
	evidence, err := s.ReadReview(ctx, p, id, reviewer, round, false, false)
	if err != nil {
		return 0, err
	}
	if allowRetained {
		if s.requireWithdrawal && !slices.Contains(evidence.ApprovedBy, reviewer) {
			return 0, gitlab.ErrPullRequestUncertain
		}
		evidence.ApprovedBy = nil
	}
	if evidence.Verdict(round, reviewer) != "" {
		return 0, gitlab.ErrPullRequestUncertain
	}
	return id, nil
}

// Bind both launch paths to the same task-local approval evidence used
// by revision checks. Only the immutable reader and store are shared.
func (d dispatcher) gitLabTask() dispatcher {
	lab := *d.lab
	d.lab = &lab
	d.follow = func(ctx context.Context, t store.Task, purpose, path string) (coder, error) {
		if d.p.Local && purpose == "review" {
			return d.launchLocal(ctx, t, path)
		}
		guard := &turnGuard{d: d, run: t}
		lab.guard = guard
		server, err := lab.launch(d, ctx, t, purpose, path)
		if err != nil {
			return nil, err
		}
		guard.coder = server
		return guard, nil
	}
	d.start = func(ctx context.Context, t store.Task) (coder, error) {
		return d.follow(ctx, t, "implement", t.Workspace)
	}
	return d
}
