// Package daemon coordinates project polling and implementation runs.
package daemon

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
	"github.com/xiefenga/batonic/internal/workspace"
)

type source interface {
	Blockers(context.Context, string, int64) ([]platform.Dependency, error)
	ClosingChanges(context.Context, string, platform.Dependency) ([]platform.ClosingChange, error)
	DefaultBranch(context.Context, string) (string, error)
	BranchSHA(context.Context, string, string) (string, error)
	PollIssues(context.Context, string, []string) ([]platform.Issue, error)
	RecheckIssue(context.Context, string, int64, []string) (platform.Issue, error)
	RecoverPullRequest(context.Context, string, int64, string, string, string) (*platform.PullRequest, error)
	DiscoverPullRequest(context.Context, string, int64, string, string, string) (*platform.PullRequest, error)
}

// Result contains only safe metadata for a single observed issue.
type Result struct {
	observedVersion                    int64
	Issue, PullRequest, InterruptedRun int64
	Phase, Reason                      string
	CI, Verdict, IssueState, Cleanup   string
	OpenThreads, Rounds                int
}

// Resume identifies a run and its expected revision. A positive Version
// binds a recovery request to the current task snapshot.
type Resume struct {
	ContinueRepair          bool
	Run, Version            int64
	SHA, Branch             string
	Coding, Repair, Session bool
	Reauthorize             bool
}

// Poll runs one explicit foreground pass. A nonzero number scopes the pass to
// one issue, without relaxing any trigger checks. A resume SHA restricts the pass
// to an explicitly requested interrupted run.
func Poll(ctx context.Context, db *store.Store, p store.Project, home string, cfg config.Settings, number int64, resume Resume) ([]Result, error) {
	d, err := githubDispatcher(db, p, home, cfg, nil, nil)
	if err != nil {
		return nil, err
	}
	return d.run(ctx, number, resume)
}

func githubDispatcher(db *store.Store, p store.Project, home string, cfg config.Settings, activities *sync.Map, policy func(context.Context, map[string][32]byte) bool) (dispatcher, error) {
	id, tokens, current, err := identity(p, github.Coder)
	if err != nil {
		return dispatcher{}, err
	}
	tokens.LocalReview = p.Identity.Local()
	d := dispatcher{credentials: current, policy: policy, activities: activities, registration: &p, db: db, p: githubProject(p), cfg: cfg, source: tokens, home: home}
	d.start = func(ctx context.Context, t store.Task) (coder, error) { return d.launch(ctx, t, id, tokens) }
	d.remote = tokens
	d.follow = func(ctx context.Context, t store.Task, purpose, path string) (coder, error) {
		if purpose == "review" {
			if d.p.Local {
				return d.launchLocal(ctx, t, path)
			}
			reviewer, read, valid, err := identity(p, github.Reviewer)
			if err != nil {
				return nil, errors.Join(errBeforeLaunch, err)
			}
			review := d
			review.credentials = func() bool { return current() && valid() }
			return review.launchRun(ctx, t, reviewer, read, purpose, path)
		}
		return d.launchRun(ctx, t, id, tokens, purpose, path)
	}
	return d, nil
}

func (d dispatcher) labels() []string {
	if d.lab != nil {
		return d.cfg.GitLab.Trigger.Labels
	}
	return d.cfg.GitHub.Trigger.Labels
}

func (d dispatcher) run(ctx context.Context, number int64, resume Resume) ([]Result, error) {
	return newScheduler(d.cfg.Scheduler.Global).pass(ctx, d, number, resume)
}

// project holds only the identities needed by the shared dispatcher.
type project struct {
	Local                                 bool `json:",omitempty"`
	ID, RepositoryID, CoderID, ReviewerID int64
	Path, Host, Repository                string
}

func githubProject(p store.Project) project {
	return project{Local: p.Identity.Local(), ID: p.ID, RepositoryID: p.RepositoryID, CoderID: p.Coder.BotID, ReviewerID: p.Reviewer.BotID, Path: p.Path, Host: p.Host, Repository: p.Repository}
}

type dispatcher struct {
	live *liveProjectPoll
	// Live observations stop at the execution boundary and return the
	// persisted snapshot for fresh validation when a slot opens.
	queueRun     func(store.Task)
	pushSync     func(context.Context, store.Task, string, func(context.Context) bool) error
	now          func() time.Time
	observations *observationPolicy
	policy       func(context.Context, map[string][32]byte) bool
	credentials  func() bool
	activities   *sync.Map
	registration *store.Project
	lab          *gitLabSource
	db           *store.Store
	p            project
	cfg          config.Settings
	source       source
	home         string
	start        func(context.Context, store.Task) (coder, error)
	remote       tracking
	follow       func(context.Context, store.Task, string, string) (coder, error)
}

// A tracked revision takes precedence over a repeated issue listing.
func (s *scheduler) pass(ctx context.Context, d dispatcher, number int64, resume Resume) ([]Result, error) {
	if resume != (Resume{}) {
		return s.schedule(ctx, d, []candidate{{issue: platform.Issue{Number: number}, resume: resume}})
	}
	tracked, err := d.db.ListPoll(ctx, d.p.ID)
	if err != nil {
		return nil, err
	}
	var items []candidate
	for _, t := range tracked {
		if number == 0 || number == t.Issue {
			items = append(items, candidate{issue: platform.Issue{Number: t.Issue}, tracked: &t})
		}
	}
	if number != 0 && len(items) > 0 {
		return s.schedule(ctx, d, items)
	}
	return s.scan(ctx, d, number, items)
}

func (s *scheduler) scan(ctx context.Context, d dispatcher, number int64, items []candidate) ([]Result, error) {
	accepted, _ := s.snapshot(d.p.ID)
	if accepted.observations != nil && !accepted.cfg.SamePolicy(d.cfg) {
		return nil, store.ErrStale
	}
	d.observations = accepted.observations
	seen := make(map[int64]bool)
	for _, item := range items {
		seen[item.issue.Number] = true
	}
	// Reconcile interrupted work before a potentially slow discovery request.
	// Preserve the original deduplication set even if a run advances.
	var recovered []Result
	var recoveryErr error
	if d.live != nil && !d.live.startupChecked {
		d.live.startupChecked = true
		var interrupted []candidate
		remaining := items[:0]
		for _, item := range items {
			if t := item.tracked; t != nil && (t.Phase == "Repairing" || t.Phase == "Coding" || t.Phase == "RunningReview" || t.Reason == "interrupted" || t.Reason == terminationUnconfirmed || t.Reason == "uncertain") {
				interrupted = append(interrupted, item)
			} else {
				remaining = append(remaining, item)
			}
		}
		items = remaining
		recovered, recoveryErr = d.live.observe(ctx, s, d, interrupted)
	}
	// Run known tasks during discovery backoff. Keep their issue numbers
	// in the deduplication set even if they finish before the scan.
	var jobs []*job
	submitted := 0
	issues, scanErr := s.discover(ctx, d, number, func() {
		jobs = s.admit(ctx, d, items)
		submitted = len(items)
	})
	if scanErr == nil {
		for _, i := range issues {
			if seen[i.Number] || !i.Eligible {
				_ = d.db.SaveTitle(ctx, d.p.ID, i.Number, i.Title)
			}
			if seen[i.Number] {
				continue
			}
			seen[i.Number] = true
			items = append(items, candidate{issue: i})
		}
	}
	if submitted == 0 {
		results, err := s.schedule(ctx, d, items)
		return append(recovered, results...), errors.Join(recoveryErr, err, scanErr)
	}
	jobs = append(jobs, s.admit(ctx, d, items[submitted:])...)
	results, err := s.wait(ctx, d.p.ID, jobs)
	return append(recovered, results...), errors.Join(recoveryErr, err, scanErr)
}

func (d dispatcher) process(ctx context.Context, item *candidate, attempt int) (Result, error) {
	if d.observations.stale() {
		return Result{}, store.ErrStale
	}
	if d.lab != nil {
		d = d.gitLabTask()
	}
	number := item.issue.Number
	if r := item.resume; r != (Resume{}) {
		t, err := d.db.Task(ctx, d.p.ID, number)
		if err != nil || !d.compatible(ctx, t) {
			return Result{}, store.ErrStale
		}
		if r.Reauthorize {
			return d.reauthorizeChange(ctx, t, r)
		}
		if r.ContinueRepair {
			return d.resumeRepair(ctx, t, r)
		}
		if r.Branch != "" && r.Coding && r.Version > 0 {
			return d.resumePublication(ctx, t, r)
		}
		if r.Version != 0 {
			return d.retryStartup(ctx, number, r, attempt)
		}
		if r.Coding {
			return d.resumeCoding(ctx, number, r.Run, r.SHA)
		}
		return d.resumeReview(ctx, number, r.Run, r.SHA)
	}
	if expected := item.tracked; expected != nil {
		t, err := d.db.Task(ctx, d.p.ID, number)
		if err != nil {
			return Result{}, err
		}
		if t.Version != expected.Version || t.ID != expected.ID || t.HeadSHA != expected.HeadSHA {
			return Result{}, store.ErrStale
		}
		if item.screenFailure != nil && attempt == 0 {
			return Result{}, *item.screenFailure
		}
		if t.RetryStep != "" {
			return d.runRequest(ctx, t, attempt)
		}
		out, err := d.pollTask(ctx, t, attempt)
		// Withdraw stale confirmations during backoff. Bind both live and
		// foreground retries to the version returned by this exact write.
		var changed grantRetry
		if errors.As(err, &changed) {
			item.tracked = &changed.task
			return out, changed.retryRead
		}
		var retry retryRead
		if t.RepairOffer != "" && errors.As(err, &retry) {
			next, e := d.offerRepair(ctx, t, "", "")
			if e != nil {
				return Result{}, e
			}
			item.tracked = &next
		}
		return out, err
	}
	return d.claim(ctx, item)
}

func (d dispatcher) issues(ctx context.Context, number int64) ([]platform.Issue, error) {
	var issues []platform.Issue
	var err error
	if number > 0 {
		var issue platform.Issue
		issue, err = d.source.RecheckIssue(ctx, d.p.Repository, number, d.labels())
		issues = []platform.Issue{issue}
	} else {
		issues, err = d.source.PollIssues(ctx, d.p.Repository, d.labels())
	}
	return issues, err
}

func result(t store.Task) Result {
	var interrupted int64
	if t.Phase == "Blocked" && t.Reason == "interrupted" && (t.Reviewed && t.RunWorkspace != t.Workspace || t.PullRequest == 0 && t.SessionID != "") {
		interrupted = t.RunID
	}
	r := Result{InterruptedRun: interrupted, Issue: t.Issue, PullRequest: t.PullRequest, Phase: store.DisplayPhase(t.Phase, t.Reason), Reason: t.Reason, Rounds: t.RepairRounds}
	if t.Phase == "AwaitingMerge" {
		r.observedVersion = t.Version
	}
	return r
}

func (d dispatcher) claim(ctx context.Context, item *candidate) (Result, error) {
	i := item.issue
	if !i.Eligible {
		return Result{Issue: i.Number, Phase: "Skipped", Reason: i.SkipReason}, nil
	}
	t, created, err := d.claimTask(ctx, i.Number)
	if err != nil {
		return Result{}, err
	}
	_ = d.db.SaveTitle(ctx, d.p.ID, i.Number, i.Title)
	if workflow.Pickup(i.Eligible, !created, t.Paused || t.Cancelled).Action != workflow.Claim {
		return d.recheck(ctx, &i, t)
	}
	item.tracked = &t
	if item.screenFailure != nil {
		return Result{}, *item.screenFailure
	}
	return d.pending(ctx, i, t, 0)
}

// A standalone target directive selects an existing branch. Reject malformed
// and duplicate directives instead of falling back to a different target.
func targetBranch(body, def string) (string, error) {
	target := def
	seen := false
	for line := range strings.SplitSeq(body, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "Target branch") {
			continue
		}
		if seen {
			return "", errors.New("multiple target branches")
		}
		target = strings.TrimSpace(v)
		seen = true
	}
	if !regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._/-]*$`).MatchString(target) ||
		strings.Contains(target, "..") || strings.Contains(target, "//") || strings.HasSuffix(target, "/") ||
		strings.HasSuffix(target, ".") || strings.Contains(target, "/.") || strings.HasSuffix(target, ".lock") {
		return "", errors.New("invalid target branch")
	}
	return target, nil
}

func (d dispatcher) current(ctx context.Context, i platform.Issue, t store.Task) bool {
	ok, err := d.checkCurrent(ctx, i, t)
	return ok && err == nil
}

func (d dispatcher) checkCurrent(ctx context.Context, i platform.Issue, t store.Task) (bool, error) {
	_, err := d.publication(ctx, t, &i)
	return err == nil, err
}

func (d dispatcher) tree(issue int64) workspace.Tree {
	if d.lab != nil {
		return workspace.ManagedGitLabTree(d.cfg.Workspace.Root, d.p.ID, issue, d.p.RepositoryID, d.p.Host, d.p.Repository)
	}
	return workspace.ManagedTree(d.cfg.Workspace.Root, d.p.ID, issue, d.p.RepositoryID, d.p.Host, d.p.Repository)
}

// Replayed polls may observe late platform evidence. Never call the agent or
// change Git state here, even if the previous run has no visible PR.
func (d dispatcher) recheck(ctx context.Context, i *platform.Issue, t store.Task) (Result, error) {
	if t.PullRequest != 0 || t.Phase != "Blocked" || t.Paused || t.Cancelled || t.CoderID != d.p.CoderID ||
		!t.CanConfirmPublication() {
		return result(t), nil
	}
	run, err := d.db.Recovery(ctx, t)
	if err != nil {
		return Result{}, err
	}
	if !run.Exited || !d.exactBinding(ctx, t, run) || !d.registered(ctx) || t.Turns == 0 && (run.Purpose != "resume_coding" || !d.compatible(ctx, t)) {
		return result(t), nil
	}
	pr := d.lateEvidence(ctx, i, t)
	if pr == nil {
		return result(t), nil
	}
	final, err := d.observations.commit(func() (store.Task, error) { return d.db.Confirm(ctx, t, pr.Number, pr.Branch, pr.HeadSHA) })
	return result(final), err
}

// Any missing or conflicting fact leaves the original block in place.
func (d dispatcher) lateEvidence(ctx context.Context, i *platform.Issue, t store.Task) *platform.PullRequest {
	tree := d.tree(t.Issue)
	path, err := tree.CodingPath(ctx, t.BaselineSHA)
	if err != nil || path != t.Workspace {
		return nil
	}
	if _, err := d.publication(ctx, t, i); err != nil {
		return nil
	}
	rev, err := tree.Inspect(ctx, t.BaselineSHA)
	if err != nil || rev.Branch == "" || rev.Branch == t.Target || rev.SHA == t.BaselineSHA ||
		rev.Branch != t.Branch || rev.SHA != t.HeadSHA {
		return nil
	}
	pr, err := d.source.DiscoverPullRequest(ctx, d.p.Repository, t.Issue, t.Target, rev.Branch, rev.SHA)
	if err != nil || pr == nil || pr.HeadSHA != rev.SHA || pr.Branch != rev.Branch || pr.Target != t.Target {
		return nil
	}
	if t.Turns == 0 {
		if remote, err := d.source.BranchSHA(ctx, d.p.Repository, rev.Branch); err != nil || remote != rev.SHA {
			return nil
		}
	}
	if after, err := tree.Inspect(ctx, t.BaselineSHA); err != nil || after != rev {
		return nil
	}
	return pr
}

// Recheck the reservation after workspace and platform calls.
func (d dispatcher) active(ctx context.Context, t store.Task) bool {
	now, err := d.db.Task(ctx, d.p.ID, t.Issue)
	return err == nil && ctx.Err() == nil && now.ID == t.ID && now.Version == t.Version && now.RunID == t.RunID && now.HeadSHA == t.HeadSHA && now.BaselineSHA == t.BaselineSHA && !now.Revoked && !now.Paused && !now.Cancelled
}
