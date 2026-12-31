package daemon

import (
	"context"
	"errors"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
)

// Only use information bound to the stored run. The worker repeats this
// selection and performs the provider and workspace checks under capacity.
func (d dispatcher) retryStep(ctx context.Context, t store.Task) string {
	if t.Phase != "Blocked" || t.Paused || t.Cancelled || t.CoderID != d.p.CoderID {
		return ""
	}
	r, err := d.db.Recovery(ctx, t)
	if err != nil {
		return ""
	}
	if t.Turns == 0 && t.SessionID == "" && !r.Observed && !r.Uncertain {
		switch {
		case t.Reason == store.StartupFetch && d.fetchTime().UnixNano() < t.FetchProviderUntil:
			return ""
		case t.Reason == store.StartupFetch && r.Exited && t.FetchDue > 0 && t.FetchAttempt < d.cfg.Execution.MaxRetries:
			return "fetch"
		case t.Reason == store.StartupFetch && (!r.Exited || t.FetchDue > 0 || t.FetchCategory == "transport" && t.FetchAttempt >= d.cfg.Execution.MaxRetries):
			return ""
		case r.IsRepair() && r.Exited && (t.Reason == store.StartupResumeLaunch || t.Reason == store.StartupResumeSession || t.Reason == "session") && t.RepairRounds < d.cfg.Repair.MaxRounds:
			return "retry-repair"
		case store.StartupFailure(t.Reason) && t.PullRequest == 0 && r.Role == "Coder" && t.HeadSHA == "" && t.Branch == "" && t.Agent == d.cfg.Coding.Agent:
			return "retry-coding"
		case store.StartupFailure(t.Reason) && r.Role == "Reviewer" && t.PullRequest > 0 && !t.Reviewed && t.Agent == d.cfg.Review.Agent:
			return "retry-review"
		}
	}
	if !r.Exited {
		return ""
	}
	switch t.Reason {
	case "retry_exhausted", "rate_limit", "ci_infrastructure", "ci_timeout":
		if t.PullRequest > 0 && d.db.Verified(ctx, t) {
			return "verify"
		}
	case "interrupted":
		if d.unprompted(t, r) {
			return "resume-session"
		}
		if !d.exactRun(ctx, t, r) {
			return ""
		}
		switch {
		case t.PullRequest == 0 && t.Branch == "" && t.HeadSHA == "":
			return "resume-coding"
		case interruptedPublication(t, r) && t.Branch != "":
			return "resume-publication"
		case r.Role == "Reviewer" && d.cfg.Review.Session == "resume":
			return "resume-review"
		}
	}
	return ""
}

func (s *scheduler) requestRetry(ctx context.Context, db *store.Store, c ipc.Control, load projectLoader) (ipc.RetryResult, error) {
	return s.retryAdmission(ctx, db, c, load, false)
}

// A probe shares the exact admission checks but never advances a read,
// queues work or wakes the scheduler.
func (s *scheduler) retryAdmission(ctx context.Context, db *store.Store, c ipc.Control, load projectLoader, probe bool) (ipc.RetryResult, error) {
	var refused ipc.RetryResult
	paths, err := db.Enabled(ctx)
	if err != nil || paths[c.Project] == "" {
		return refused, store.ErrStale
	}
	d, err := load(ctx, c.Project, paths[c.Project])
	if err != nil {
		return refused, err
	}
	t, err := db.Task(ctx, c.Project, c.Issue)
	if err != nil || c.Action != "retry" || t.ID != c.Task || t.Paused || t.Cancelled || !d.compatible(ctx, t) {
		return refused, store.ErrStale
	}
	step := d.retryStep(ctx, t)
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := db.Task(ctx, c.Project, c.Issue)
	if err != nil || current.ID != t.ID || current.Paused || current.Cancelled {
		return refused, store.ErrStale
	}
	if !probe && current.RetryStep != "" && c.Version == current.Version-1 {
		return ipc.RetryResult{Step: current.RetryStep, Queued: true}, nil
	}
	if current.Version != c.Version || t.Version != current.Version {
		return refused, store.ErrStale
	}
	saved, err := db.ReadRetry(ctx, taskRetry(t))
	if err != nil {
		return refused, err
	}
	q := s.projects[c.Project]
	if saved.Attempt > 0 {
		now := s.now()
		if saved.Advanced {
			return ipc.RetryResult{Step: "check", Queued: true}, nil
		}
		if saved.Reason == "rate_limit" && saved.ProviderUntil == 0 && now.Before(saved.Due) {
			return refused, store.ErrStale
		}
		if probe {
			if saved.ProviderUntil > now.UnixNano() {
				return refused, store.ErrStale
			}
			return ipc.RetryResult{Step: "check"}, nil
		}
		if err = db.AdvanceRead(ctx, saved, now); err != nil {
			return refused, err
		}
		if !now.Before(saved.Due) {
			return ipc.RetryResult{Step: "check", Queued: true}, nil
		}
		if q != nil && q.wake[c.Issue] != nil {
			select {
			case q.wake[c.Issue] <- struct{}{}:
			default:
			}
		} else {
			s.notifyRetry(c)
		}
		return ipc.RetryResult{Step: "check"}, nil
	}
	if t.RetryStep != "" {
		return ipc.RetryResult{Step: t.RetryStep, Queued: true}, nil
	}
	if q != nil {
		if _, held := q.seen[c.Issue]; held {
			return refused, store.ErrStale
		}
	}
	if step == "" {
		return refused, store.ErrStale
	}
	if probe {
		return ipc.RetryResult{Step: step}, nil
	}
	if err = db.QueueRetry(ctx, t, step, d.cfg.Execution.MaxRetries); err != nil {
		return refused, err
	}
	c.Version++
	s.notifyRetry(c)
	return ipc.RetryResult{Step: step}, nil
}

// Coalesce only within one project. Its existing poll loop owns all reads.
type retryInbox struct {
	ready  chan struct{}
	issues map[int64]ipc.Control
}

func (s *scheduler) inbox(id int64) *retryInbox {
	if s.inboxes == nil {
		s.inboxes = make(map[int64]*retryInbox)
	}
	if s.inboxes[id] == nil {
		s.inboxes[id] = &retryInbox{ready: make(chan struct{}, 1), issues: make(map[int64]ipc.Control)}
	}
	return s.inboxes[id]
}

func (s *scheduler) notifyRetry(c ipc.Control) {
	box := s.inbox(c.Project)
	box.issues[c.Issue] = c
	select {
	case box.ready <- struct{}{}:
	default:
	}
}

func (d dispatcher) dispatchRequest(ctx context.Context, t store.Task, attempt int) (Result, error) {
	d.cfg.Execution.MaxRetries = min(d.cfg.Execution.MaxRetries, t.RetryLimit)
	paths, err := d.db.Enabled(ctx)
	if err != nil || paths[t.ProjectID] != d.p.Path || !d.compatible(ctx, t) || d.retryStep(ctx, t) != t.RetryStep {
		return Result{}, store.ErrStale
	}
	r := Resume{Version: t.Version, Run: t.RunID, SHA: t.HeadSHA}
	switch t.RetryStep {
	case "verify":
		rev, err := d.readRevision(ctx, t)
		d.recordStatus(ctx, t, rev, err, nil)
		if triggerRevoked(rev, err) {
			return Result{}, store.ErrStale
		}
		if attempt < d.cfg.Execution.MaxRetries {
			if errors.Is(err, github.ErrMergeabilityPending) {
				return Result{}, retryRead{"mergeability", err}
			}
			if platform.Retryable(err) {
				return Result{}, retryRead{"revision", err}
			}
		}
		if err != nil || rev.Merged || rev.Closed || rev.Conflict || rev.HeadSHA != t.HeadSHA || rev.BaseSHA != t.BaselineSHA {
			return Result{}, store.ErrStale
		}
		allowed, err := d.authority(ctx, t)
		if platform.Retryable(err) && attempt < d.cfg.Execution.MaxRetries {
			return Result{}, retryRead{"trigger", err}
		}
		if err != nil || !allowed || !d.compatible(ctx, t) {
			return Result{}, store.ErrStale
		}
		next, err := d.observations.commit(func() (store.Task, error) { return d.db.FinishRetry(ctx, t, true) })
		return result(next), err
	case "resume-publication":
		r.Coding, r.Branch = true, t.Branch
		return d.resumePublication(ctx, t, r)
	case "resume-coding":
		return d.resumeCodingTask(ctx, t)
	case "resume-review":
		return d.resumeReviewTask(ctx, t)
	case "fetch":
		return d.pollTask(ctx, t, attempt)
	case "retry-coding":
		r.Coding = true
	case "retry-repair":
		r.Repair = true
	case "resume-session":
		r.Session = true
	case "retry-review":
	default:
		return Result{}, store.ErrStale
	}
	if t.PullRequest == 0 {
		r.SHA = t.BaselineSHA
	}
	return d.retryStartup(ctx, t.Issue, r, attempt)
}

func (d dispatcher) runRequest(ctx context.Context, t store.Task, attempt int) (Result, error) {
	out, err := d.dispatchRequest(ctx, t, attempt)
	var read retryRead
	if ctx.Err() != nil || errors.As(err, &read) {
		return out, err
	}
	// Successful reservations already consumed the intent. Retire refusals
	// and dependency waits without changing the original block or fetch clock.
	if _, e := d.db.FinishRetry(ctx, t, false); e != nil && !errors.Is(e, store.ErrStale) {
		err = errors.Join(err, e)
	}
	return out, err
}
