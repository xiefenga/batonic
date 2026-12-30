package daemon

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/xiefenga/batonic/internal/store"
)

// Only the project's polling goroutine touches jobs. Completion channels
// allow a pass to collect finished runs without waiting for slower siblings.
type liveProjectPoll struct {
	jobs    map[int64]*job
	retries map[int64]readRetry
	log     *slog.Logger
}

type readRetry struct {
	item    candidate
	policy  *observationPolicy
	attempt int
	due     time.Time
}

func newLiveProjectPoll(log *slog.Logger) *liveProjectPoll {
	return &liveProjectPoll{jobs: make(map[int64]*job), retries: make(map[int64]readRetry), log: log}
}

func (p *liveProjectPoll) collect() {
	for number, j := range p.jobs {
		select {
		case <-j.done:
			delete(p.jobs, number)
			if j.err != nil {
				p.log.Error("daemon.poll_failed", "project_id", uint64(j.d.p.ID))
			} else if j.result.Phase == "Blocked" {
				p.log.Warn("daemon.task_blocked", "project_id", uint64(j.d.p.ID))
			}
		default:
		}
	}
}

func (p *liveProjectPoll) observe(ctx context.Context, s *scheduler, d dispatcher, items []candidate) ([]Result, error) {
	d.live = nil
	var results []Result
	var errs []error
	for _, item := range items {
		if ctx.Err() != nil || d.observations.stale() {
			return results, errors.Join(ctx.Err(), store.ErrStale)
		}
		number := item.issue.Number
		attempt := 0
		if retry, ok := p.retries[number]; ok {
			if retry.policy == d.observations && item.tracked != nil && retry.item.tracked.ID == item.tracked.ID &&
				retry.item.tracked.Version == item.tracked.Version && retry.item.tracked.HeadSHA == item.tracked.HeadSHA {
				if s.now().Before(retry.due) {
					continue
				}
				attempt, item.order = retry.attempt, retry.item.order
			}
			delete(p.retries, number)
		}
		r, err := p.observeTask(ctx, s, d, &item, attempt)
		if err != nil {
			errs = append(errs, err)
		} else {
			results = append(results, r)
		}
	}
	return results, errors.Join(errs...)
}

func (p *liveProjectPoll) observeTask(ctx context.Context, s *scheduler, d dispatcher, item *candidate, attempt int) (Result, error) {
	number := item.issue.Number
	queued := p.jobs[number]
	if queued != nil {
		// Never reconcile a live process. Only pending follow-ups need
		// refreshed evidence before their next admission.
		if item.tracked == nil || item.tracked.Pending || !s.beginRefresh(queued) {
			return Result{}, nil
		}
		item.order = queued.order
	}
	var next *store.Task
	reader := d
	reader.queueRun = func(t store.Task) { next = &t }
	r, err := reader.process(ctx, item, attempt)
	if queued != nil {
		if !s.finishRefresh(queued, d, next) {
			delete(p.jobs, number)
		}
	} else if next != nil {
		work := candidate{order: item.order, issue: item.issue, tracked: next}
		for _, j := range s.submit(ctx, d, []candidate{work}) {
			p.jobs[number] = j
		}
	}
	if !errors.Is(err, errRetryObservation) {
		return r, err
	}
	p.retries[item.issue.Number] = readRetry{
		item: *item, policy: d.observations, attempt: attempt + 1,
		due: s.now().Add(retryDelay(d.cfg.Execution.RetryInterval, attempt)),
	}
	return result(*item.tracked), nil
}

// Service earlier retry deadlines between regular passes without waking
// discovery or allocating a timer or goroutine for each tracked task.
func (p *liveProjectPoll) wait(ctx context.Context, s *scheduler, d dispatcher, changed <-chan struct{}, wait time.Duration) {
	poll := s.now().Add(wait)
	for {
		next := poll
		for number, retry := range p.retries {
			if retry.policy.stale() {
				delete(p.retries, number)
			} else if retry.due.Before(next) {
				next = retry.due
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
			return
		case <-s.after(next.Sub(s.now())):
		}
		if next.Equal(poll) {
			return
		}
		for number, retry := range p.retries {
			now := s.now()
			if ctx.Err() != nil || !now.Before(poll) {
				return
			}
			if retry.due.After(now) {
				continue
			}
			delete(p.retries, number)
			d.observations = retry.policy
			r, err := p.observeTask(ctx, s, d, &retry.item, retry.attempt)
			if err != nil {
				p.log.Error("daemon.poll_failed", "project_id", uint64(d.p.ID))
			} else if r.Phase == "Blocked" {
				p.log.Warn("daemon.task_blocked", "project_id", uint64(d.p.ID))
			}
		}
	}
}

func (s *scheduler) beginRefresh(j *job) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.projects[j.d.p.ID]
	if q == nil || !slices.Contains(q.pending, j) {
		return false
	}
	j.refreshing = true
	return true
}

// A control, quarantine or policy reload can remove the job during a read.
// Never recreate a lost reservation or dispatch a superseded snapshot.
func (s *scheduler) finishRefresh(j *job, d dispatcher, next *store.Task) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.projects[d.p.ID]
	if q == nil {
		return false
	}
	i := slices.Index(q.pending, j)
	if i < 0 {
		return false
	}
	defer s.fill()
	if next != nil && j.ctx.Err() == nil && !d.observations.stale() {
		j.tracked, j.d, j.refreshing = next, d, false
		return true
	}
	q.pending = slices.Delete(q.pending, i, i+1)
	if len(q.pending) == 0 {
		s.ready = slices.DeleteFunc(s.ready, func(p *projectQueue) bool { return p == q })
	}
	j.err = store.ErrStale
	s.finish(q, j)
	return false
}
