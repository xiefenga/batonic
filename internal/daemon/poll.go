// Package daemon coordinates project polling and implementation runs.
package daemon

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
	"github.com/xiefenga/batonic/internal/workspace"
)

type source interface {
	DefaultBranch(context.Context, string) (string, error)
	BranchSHA(context.Context, string, string) (string, error)
	PollIssues(context.Context, string, []string) ([]platform.Issue, error)
	RecheckIssue(context.Context, string, int64, []string) (platform.Issue, error)
	DiscoverPullRequest(context.Context, string, int64, string, string, string) (*platform.PullRequest, error)
}

// Result contains only safe metadata for a single observed issue.
type Result struct {
	Issue, PullRequest, InterruptedRun int64
	Phase, Reason                      string
	CI, Verdict, IssueState, Cleanup   string
	OpenThreads, Rounds                int
}

// Resume identifies one interrupted run and its expected revision.
type Resume struct {
	Run    int64
	SHA    string
	Coding bool
}

// Poll runs one explicit foreground pass. A nonzero number scopes the pass to
// one issue, without relaxing any trigger checks. A resume SHA restricts the pass
// to an explicitly requested interrupted run.
func Poll(ctx context.Context, db *store.Store, p store.Project, home string, cfg config.Settings, number int64, resume Resume) ([]Result, error) {
	id, tokens, err := identity(p, github.Coder)
	if err != nil {
		return nil, err
	}
	d := dispatcher{db: db, p: githubProject(p), cfg: cfg, source: tokens, home: home}
	d.start = func(ctx context.Context, t store.Task) (coder, error) { return d.launch(ctx, t, id, tokens) }
	d.remote = tokens
	d.follow = func(ctx context.Context, t store.Task, purpose, path string) (coder, error) {
		if purpose == "review" {
			reviewer, read, err := identity(p, github.Reviewer)
			if err != nil {
				return nil, err
			}
			return d.launchRun(ctx, t, reviewer, read, purpose, path)
		}
		return d.launchRun(ctx, t, id, tokens, purpose, path)
	}
	return d.run(ctx, number, resume)
}

func (d dispatcher) labels() []string {
	if d.lab != nil {
		return d.cfg.GitLab.Trigger.Labels
	}
	return d.cfg.GitHub.Trigger.Labels
}

func (d dispatcher) run(ctx context.Context, number int64, resume Resume) ([]Result, error) {
	var err error
	if resume != (Resume{}) {
		var result Result
		if resume.Coding {
			result, err = d.resumeCoding(ctx, number, resume.Run, resume.SHA)
		} else {
			result, err = d.resumeReview(ctx, number, resume.Run, resume.SHA)
		}
		if err != nil {
			return nil, err
		}
		return []Result{result}, nil
	}
	return d.pass(ctx, number)
}

// project holds only the identities needed by the shared dispatcher.
type project struct {
	ID, RepositoryID, CoderID, ReviewerID int64
	Path, Host, Repository                string
}

func githubProject(p store.Project) project {
	return project{ID: p.ID, RepositoryID: p.RepositoryID, CoderID: p.Coder.BotID, ReviewerID: p.Reviewer.BotID, Path: p.Path, Host: p.Host, Repository: p.Repository}
}

type dispatcher struct {
	lab    *gitLabSource
	db     *store.Store
	p      project
	cfg    config.Settings
	source source
	home   string
	start  func(context.Context, store.Task) (coder, error)
	remote tracking
	follow func(context.Context, store.Task, string, string) (coder, error)
}

func (d dispatcher) poll(ctx context.Context, number int64) ([]Result, error) {
	var issues []platform.Issue
	var err error
	if number > 0 {
		var issue platform.Issue
		issue, err = d.source.RecheckIssue(ctx, d.p.Repository, number, d.labels())
		issues = []platform.Issue{issue}
	} else {
		issues, err = d.source.PollIssues(ctx, d.p.Repository, d.labels())
	}
	if err != nil {
		return nil, err
	}
	var results []Result
	for _, issue := range issues {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		r, err := d.dispatch(ctx, issue)
		if err != nil {
			return results, err
		}
		results = append(results, r)
	}
	return results, nil
}

func result(t store.Task) Result {
	var interrupted int64
	if t.Phase == "Blocked" && t.Reason == "interrupted" && (t.Reviewed && t.RunWorkspace != t.Workspace || t.PullRequest == 0 && t.SessionID != "") {
		interrupted = t.RunID
	}
	return Result{InterruptedRun: interrupted, Issue: t.Issue, PullRequest: t.PullRequest, Phase: t.Phase, Reason: t.Reason, Rounds: t.RepairRounds}
}

func (d dispatcher) dispatch(ctx context.Context, i platform.Issue) (Result, error) {
	if !i.Eligible {
		return Result{Issue: i.Number, Phase: "Skipped", Reason: i.SkipReason}, nil
	}
	t, created, err := d.db.Claim(ctx, d.p.ID, i.Number)
	if err != nil {
		return Result{}, err
	}
	if workflow.Pickup(i.Eligible, !created, t.Paused || t.Cancelled).Action != workflow.Claim {
		return d.recheck(ctx, i, t)
	}
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	outcome := d.implement(ctx, i, &t)
	// Persist a blocked result even if the agent exhausted its deadline.
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if ctx.Err() != nil {
		outcome = blocked("interrupted")
	}
	final, err := d.db.Finish(finish, t, outcome)
	return result(final), err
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
	now, err := d.source.RecheckIssue(ctx, d.p.Repository, i.Number, d.labels())
	if err != nil || !now.Eligible || now.Number != i.Number || now.ID != i.ID ||
		(t.Turns == 0 && !now.UpdatedAt.Equal(i.UpdatedAt)) || now.Title != i.Title || now.Body != i.Body {
		return false
	}
	def, err := d.source.DefaultBranch(ctx, d.p.Repository)
	if err != nil {
		return false
	}
	target, err := targetBranch(now.Body, def)
	if err != nil || target != t.Target {
		return false
	}
	sha, err := d.source.BranchSHA(ctx, d.p.Repository, target)
	return err == nil && sha == t.BaselineSHA
}

func (d dispatcher) tree(issue int64) workspace.Tree {
	if d.lab != nil {
		return workspace.ManagedGitLabTree(d.cfg.Workspace.Root, d.p.ID, issue, d.p.RepositoryID, d.p.Host, d.p.Repository)
	}
	return workspace.ManagedTree(d.cfg.Workspace.Root, d.p.ID, issue, d.p.RepositoryID, d.p.Host, d.p.Repository)
}

// Replayed polls may observe late platform evidence. Never call the agent or
// change Git state here, even if the previous run has no visible PR.
func (d dispatcher) recheck(ctx context.Context, i platform.Issue, t store.Task) (Result, error) {
	if t.PullRequest != 0 || t.Phase != "Blocked" || t.Paused || t.Cancelled || t.Turns == 0 || t.CoderID != d.p.CoderID ||
		(t.Reason != "ambiguous" && t.Reason != "uncertain") {
		return result(t), nil
	}
	pr := d.lateEvidence(ctx, i, t)
	if pr == nil {
		return result(t), nil
	}
	final, err := d.db.Confirm(ctx, t, pr.Number, pr.Branch, pr.HeadSHA)
	return result(final), err
}

// Any missing or conflicting fact leaves the original block in place.
func (d dispatcher) lateEvidence(ctx context.Context, i platform.Issue, t store.Task) *platform.PullRequest {
	tree := d.tree(i.Number)
	path, err := tree.CodingPath(ctx, t.BaselineSHA)
	if err != nil || path != t.Workspace || !d.current(ctx, i, t) {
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
	if after, err := tree.Inspect(ctx, t.BaselineSHA); err != nil || after != rev {
		return nil
	}
	return pr
}
