package daemon

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

// The request deadline bounds admission only. The daemon owns any queued job.
func (s *scheduler) requestRetry(ctx, lifetime context.Context, db *store.Store, c ipc.Control, load projectLoader) ipc.RetryResult {
	paths, err := db.Enabled(ctx)
	if err != nil || paths[c.Project] == "" {
		return ipc.RetryResult{Outcome: "disabled"}
	}
	t, err := db.Task(ctx, c.Project, c.Issue)
	if err != nil || c.Action != "retry" || t.ID != c.Task {
		return ipc.RetryResult{Outcome: "stale"}
	}
	if t.Cancelled {
		return ipc.RetryResult{Outcome: "cancelled"}
	}
	if t.Paused {
		return ipc.RetryResult{Outcome: "paused"}
	}
	if t.RetryStep != "" && (c.Version == t.Version-1 || c.Version == t.Version) {
		return ipc.RetryResult{Step: t.RetryStep, Outcome: "already queued"}
	}
	if t.Version != c.Version {
		return ipc.RetryResult{Outcome: "stale"}
	}
	if t.Reason == "review_missing" {
		return ipc.RetryResult{Outcome: "review missing"}
	}
	d, err := load(ctx, c.Project, paths[c.Project])
	if err != nil || d.p.ID != c.Project || d.p.Path != paths[c.Project] || !d.compatible(ctx, t) {
		return ipc.RetryResult{Outcome: "configuration"}
	}
	step := d.retryStep(ctx, t)
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := db.Task(ctx, c.Project, c.Issue)
	if err != nil || current.ID != t.ID {
		return ipc.RetryResult{Outcome: "stale"}
	}
	if current.Version == c.Version+1 && current.RetryStep != "" {
		return ipc.RetryResult{Step: current.RetryStep, Outcome: "already queued"}
	}
	if current.Version != t.Version || lifetime.Err() != nil {
		return ipc.RetryResult{Outcome: "stale"}
	}
	if p := s.sleeping[c.Project]; p != nil {
		if r, ok := p.retries[c.Issue]; ok && !r.policy.stale() && r.item.tracked != nil && r.item.tracked.ID == t.ID && r.item.tracked.Version == t.Version {
			if r.item.advanced {
				return ipc.RetryResult{Step: "check", Outcome: "already queued"}
			}
			r.item.advanced = true
			r.due = time.Time{}
			p.retries[c.Issue] = r
			select {
			case p.wake <- struct{}{}:
			default:
			}
			return ipc.RetryResult{Step: "check", Outcome: "accepted"}
		}
	}
	if q := s.projects[c.Project]; q != nil {
		if j := q.backoff[c.Issue]; j != nil && j.tracked != nil && j.tracked.Version == t.Version && j.tracked.ID == t.ID {
			if j.advanced {
				return ipc.RetryResult{Step: "check", Outcome: "already queued"}
			}
			close(j.wake)
			j.advanced = true
			return ipc.RetryResult{Step: "check", Outcome: "accepted"}
		}
		if _, held := q.seen[c.Issue]; held || q.quarantined >= q.limit {
			return ipc.RetryResult{Outcome: "busy"}
		}
	}
	if step == "" {
		return ipc.RetryResult{Outcome: "unsupported"}
	}
	if s.quarantined >= s.limit {
		return ipc.RetryResult{Outcome: "busy"}
	}
	if p, ok := s.settings[c.Project]; ok && !p.cfg.SamePolicy(d.cfg) {
		return ipc.RetryResult{Outcome: "configuration"}
	}
	queued, err := db.QueueRetry(ctx, t, step)
	if err != nil {
		return ipc.RetryResult{Outcome: "stale"}
	}
	jobs := s.submitLocked(lifetime, d, []candidate{{issue: platform.Issue{Number: t.Issue}, tracked: &queued, retry: true}})
	s.retryWorkers.Go(func() { _, _ = s.wait(lifetime, c.Project, jobs) })
	return ipc.RetryResult{Step: step, Outcome: "accepted"}
}

func (d dispatcher) retryStep(ctx context.Context, t store.Task) string {
	if t.Phase != "Blocked" || t.RunID == 0 || t.Paused || t.Cancelled || t.Revoked || t.CoderID != d.p.CoderID {
		return ""
	}
	r, err := d.db.Recovery(ctx, t)
	if err != nil {
		return ""
	}
	if t.Turns == 0 && t.SessionID == "" && !r.Observed && (store.StartupFailure(t.Reason) || t.Reason == "session" && r.IsRepair()) {
		switch {
		case r.IsRepair() && r.Exited && t.RepairRounds < d.cfg.Repair.MaxRounds && t.Agent == d.cfg.Coding.Agent:
			return "retry-repair"
		case !r.IsRepair() && r.Role == "Coder" && t.PullRequest == 0 && t.Agent == d.cfg.Coding.Agent:
			return "retry-coding"
		case r.Role == "Reviewer" && t.PullRequest > 0 && !t.Reviewed && t.Agent == d.cfg.Review.Agent:
			return "retry-review"
		}
	}
	if !r.Exited {
		return ""
	}
	if t.Reason == "interrupted" && d.unprompted(t, r) {
		return "resume-session"
	}
	if !d.exactRun(ctx, t, r) {
		return ""
	}
	if t.Reason == "interrupted" {
		if r.Role == "Coder" && !r.IsRepair() && t.PullRequest == 0 && t.HeadSHA == "" && t.Branch == "" {
			return "resume-coding"
		}
		if r.Role == "Reviewer" && d.cfg.Review.Session == "resume" {
			return "resume-review"
		}
	} else if store.VerificationFailure(t.Reason) && t.PullRequest > 0 && r.Verified {
		return "verify"
	}
	return ""
}

func (d dispatcher) dispatchRetry(ctx context.Context, t store.Task, attempt int) (out Result, err error) {
	// A shutdown before reservation leaves the intent for the next daemon.
	// After reservation the version has changed, so this cleanup is a no-op.
	defer func() {
		if ctx.Err() == nil && (out.Phase == "Waiting" || err != nil && !errors.Is(err, errRetryObservation)) {
			_, e := d.db.FinishRetry(ctx, t, false)
			if e != nil && !errors.Is(e, store.ErrStale) {
				err = errors.Join(err, e)
			}
		}
	}()
	paths, loadErr := d.db.Enabled(ctx)
	if loadErr != nil || paths[t.ProjectID] != d.p.Path || t.RetryStep == "" || !d.compatible(ctx, t) || d.retryStep(ctx, t) != t.RetryStep {
		return Result{}, store.ErrStale
	}
	switch t.RetryStep {
	case "resume-coding":
		return d.continueCoding(ctx, t, t.RunID, t.BaselineSHA)
	case "resume-review":
		return d.continueReview(ctx, t, t.RunID, t.HeadSHA)
	case "verify":
		return d.retryVerification(ctx, t)
	default:
		r := Resume{Run: t.RunID, Version: t.Version, SHA: t.HeadSHA, Coding: t.RetryStep == "retry-coding", Repair: t.RetryStep == "retry-repair", Session: t.RetryStep == "resume-session"}
		if t.PullRequest == 0 {
			r.SHA = t.BaselineSHA
		}
		return d.retryStartup(ctx, t.Issue, r, attempt)
	}
}

// Restore normal observation only. A later poll decides whether to launch.
func (d dispatcher) retryVerification(ctx context.Context, t store.Task) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	observed := t
	observed.Phase = "Reviewing"
	r, ci, err := d.observe(ctx, observed, d.cfg.Execution.MaxRetries)
	if err != nil || r.HeadSHA != t.HeadSHA || r.BaseSHA != t.BaselineSHA || r.Merged || r.Closed || r.Conflict || strings.EqualFold(r.IssueState, "closed") || !d.authorized(ctx, t) || !d.compatible(ctx, t) {
		return Result{}, store.ErrStale
	}
	if d.cfg.CI.Mode != "disabled" && (ci.HeadSHA != t.HeadSHA || ci.State == "infrastructure") {
		return Result{}, store.ErrStale
	}
	next, err := d.observations.commit(func() (store.Task, error) { return d.db.FinishRetry(ctx, t, true) })
	return result(next), err
}
