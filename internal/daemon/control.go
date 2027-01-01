package daemon

import (
	"context"
	"strings"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workspace"
)

// Control applies an offline request under the caller's exclusive polling lock.
func Control(ctx context.Context, db *store.Store, home string, c ipc.Control, prepare func(context.Context, *store.Store, string, string) (Target, error)) error {
	return newScheduler(1).control(ctx, db, c, func(ctx context.Context, id int64, path string) (dispatcher, error) {
		t, err := prepare(ctx, db, home, path)
		if err != nil {
			return dispatcher{}, err
		}
		if t.GitLab.ID == id && t.GitLab.Path == path {
			return gitLabDispatcher(ctx, db, t.GitLab, home, t.Settings)
		}
		if t.GitHub.ID == id && t.GitHub.Path == path {
			return githubDispatcher(db, t.GitHub, home, t.Settings, nil, nil)
		}
		return dispatcher{}, store.ErrStale
	})
}

func (s *scheduler) control(ctx context.Context, db *store.Store, c ipc.Control, load projectLoader) error {
	t, err := db.Task(ctx, c.Project, c.Issue)
	if err != nil || t.ID != c.Task || t.Version != c.Version || t.Cancelled || t.Phase == "Done" {
		return store.ErrStale
	}
	switch c.Action {
	case "pause", "cancel":
	case "grant-repair":
		if t.Paused || t.Phase != "Blocked" || t.Reason != "repair_limit" || t.RepairOffer == "" {
			return store.ErrStale
		}
		paths, err := db.Enabled(ctx)
		if err != nil || paths[c.Project] == "" {
			return store.ErrStale
		}
		accepted, _ := s.snapshot(c.Project)
		d, err := load(ctx, c.Project, paths[c.Project])
		if err != nil || d.p.ID != t.ProjectID {
			return store.ErrStale
		}
		d.observations = accepted.observations
		return d.grantRepair(ctx, t)
	case "resume":
		if !t.Paused || t.Reason == terminationUnconfirmed {
			return store.ErrStale
		}
		paths, err := db.Enabled(ctx)
		if err != nil || paths[c.Project] == "" {
			return store.ErrStale
		}
		d, err := load(ctx, c.Project, paths[c.Project])
		if err != nil || !d.canResume(ctx, t) || !d.compatible(ctx, t) {
			return store.ErrStale
		}
	default:
		return store.ErrStale
	}
	// Serialize the CAS and cancellation with admission. Long-running
	// observations above are speculative and cannot authorize a stale write.
	s.mu.Lock()
	q := s.projects[c.Project]
	if q != nil && c.Action == "resume" {
		if _, held := q.seen[c.Issue]; held {
			s.mu.Unlock()
			return store.ErrStale
		}
	}
	_, err = db.SetControls(ctx, t, c.Action == "pause", c.Action == "cancel")
	if err == nil && q != nil && q.stops[c.Issue] != nil {
		q.stops[c.Issue]()
	}
	s.mu.Unlock()
	if err == nil && c.Action != "resume" {
		s.cancelPending(c.Project)
		s.withdrawTask(ctx, db, "", t.ID)
	}
	return err
}

// Clearing a pause never changes phase, starts an agent or clears a block.
func (d dispatcher) canResume(ctx context.Context, t store.Task) bool {
	if !d.compatible(ctx, t) || d.p.ID != t.ProjectID || t.CoderID != d.p.CoderID {
		return false
	}
	i, err := d.source.RecheckIssue(ctx, d.p.Repository, t.Issue, d.labels())
	if err != nil || !i.Eligible || i.Number != t.Issue {
		return false
	}
	if t.Pending {
		return t.Phase == "Pending" && (t.RunID == 0 || d.authorized(ctx, t))
	}
	if t.Phase == "Blocked" && t.Reason == store.StartupFetch {
		proof, err := d.db.Recovery(ctx, t)
		if err != nil || !proof.Exited || proof.Observed || t.FetchCategory == "" || t.SessionID != "" || t.Turns != 0 || t.PullRequest != 0 {
			return false
		}
		tip, err := d.fetchTip(ctx, i, t.Target)
		if err != nil {
			return false
		}
		from := t.BaselineSHA
		t.BaselineSHA = tip
		return d.fetchReady(ctx, t, i, from) == nil
	}
	// Linked changes verify their target in revision below.
	if t.PullRequest > 0 {
		if !d.authorized(ctx, t) {
			return false
		}
	} else if !d.current(ctx, i, t) {
		return false
	}
	if t.Phase == "Blocked" {
		legacyRepair := t.Reason == "session" && t.PullRequest > 0 && t.RunWorkspace == t.Workspace && t.Turns == 0
		if t.Reason != "repair_limit" && t.Reason != "interrupted" && !store.StartupFailure(t.Reason) && !legacyRepair {
			return false
		}
		if t.RunWorkspace == t.Workspace && t.PullRequest > 0 && t.Reason != "repair_limit" && t.Reason != "interrupted" {
			r, err := d.db.Recovery(ctx, t)
			if err != nil || !r.IsRepair() || !r.Exited || r.Observed || t.SessionID != "" || t.Turns != 0 {
				return false
			}
		}
		if t.Reason == "interrupted" {
			r, err := d.db.Recovery(ctx, t)
			if err != nil || !r.Exited {
				return false
			}
			exact := d.exactRun(ctx, t, r)
			if !exact && (r.Purpose == "resume_repair" || !d.unprompted(t, r)) {
				return false
			}
			if r.IsRepair() && exact && r.Baseline == t.HeadSHA && t.RunWorkspace == t.Workspace && t.Branch != t.Target {
				if tip, e := d.db.RepairTarget(ctx, t); e == nil {
					tree := d.tree(t.Issue)
					_, _, e = tree.ResumeDirectories(ctx, t.Workspace, workspace.Revision{SHA: t.HeadSHA, Branch: t.Branch}, tip)
					if e != nil || !d.repairRefs(ctx, t, tip) {
						return false
					}
					rev, e := d.revision(ctx, t)
					return e == nil && !rev.Closed && !rev.Merged && !triggerRevoked(rev, e) && rev.HeadSHA == t.HeadSHA && rev.TargetSHA == tip && rev.BaseSHA == t.BaselineSHA && (!rev.Conflict || tree.ResolvedMerge(ctx, t.Workspace, tip))
				}
			}
		}
	} else if t.Phase != "Reviewing" && t.Phase != "AwaitingMerge" {
		return false
	} else if t.Turns == 0 && t.RunID > 0 {
		prior, err := d.db.Recovery(ctx, t)
		if err != nil {
			return false
		}
		switch prior.Purpose {
		case "unstarted_review":
			if t.Agent != d.cfg.Review.Agent {
				return false
			}
		case "unstarted_repair":
			if t.Agent != d.cfg.Coding.Agent || t.RunWorkspace != t.Workspace {
				return false
			}
		}
	}
	tree := d.tree(t.Issue)
	if t.PullRequest == 0 {
		if t.Agent != d.cfg.Coding.Agent || t.RunWorkspace != t.Workspace {
			return false
		}
		pr, err := d.source.DiscoverPullRequest(ctx, d.p.Repository, t.Issue, t.Target, "", "")
		return err == nil && pr == nil && (store.StartupFailure(t.Reason) || tree.Verify(ctx, t.Workspace, workspace.Revision{SHA: t.BaselineSHA}) == nil)
	}
	r, err := d.revision(ctx, t)
	if err != nil || strings.EqualFold(r.IssueState, "closed") || r.Merged || r.Closed || r.Conflict || r.HeadSHA != t.HeadSHA || r.BaseSHA != t.BaselineSHA || tree.Verify(ctx, t.Workspace, workspace.Revision{SHA: t.HeadSHA, Branch: t.Branch}) != nil {
		return false
	}
	coder, err := d.db.Session(ctx, t, "Coder")
	if err != nil || coder.ID == "" || coder.Agent != d.cfg.Coding.Agent || coder.Workspace != t.Workspace {
		return false
	}
	if t.ReviewSHA != "" && d.cfg.Review.Session != "fresh" {
		reviewer, err := d.db.Session(ctx, t, "Reviewer")
		tree.Role = workspace.Review
		path, e := tree.ReviewPath(ctx, t.HeadSHA)
		if err != nil || e != nil || reviewer.ID == "" || reviewer.Agent != d.cfg.Review.Agent || reviewer.Workspace != path {
			return false
		}
	}
	return true
}
