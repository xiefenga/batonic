package daemon

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

// Share one scheduler across concurrent project passes. Only admitted tasks
// get goroutines. The mutex serializes admission with short control updates.
type scheduler struct {
	sleeping                   map[int64]*liveProjectPoll
	retryWorkers               sync.WaitGroup
	reloadMu                   sync.Mutex
	settings                   map[int64]projectSettings
	changed                    chan struct{}
	mu                         sync.Mutex
	nextOrder                  uint64
	now                        func() time.Time
	after                      func(time.Duration) <-chan time.Time
	limit, active, quarantined int
	projects                   map[int64]*projectQueue
	ready                      []*projectQueue
}

type projectQueue struct {
	limit, active, quarantined int
	backoff                    map[int64]*job
	pending                    []*job
	stops                      map[int64]context.CancelFunc
	seen                       map[int64]bool // present while reserved, true when quarantined
}

type candidate struct {
	retry   bool
	order   uint64 // retained across live follow-up refreshes
	issue   platform.Issue
	tracked *store.Task
	resume  Resume
}

// A pending worker already passed live screening. Replaying only the
// screen would clear its attempt before the worker reads the baseline.
func (c candidate) workerRetry() bool {
	return c.retry || c.tracked != nil && c.tracked.Pending && c.tracked.Backoff.PendingWorker
}

type job struct {
	candidate
	wake       chan struct{}
	refreshing bool // pending snapshot is being revalidated by the live poll
	attempt    int
	ctx        context.Context
	d          dispatcher
	done       chan struct{}
	result     Result
	err        error
}

func newScheduler(global int) *scheduler {
	return &scheduler{sleeping: make(map[int64]*liveProjectPoll), changed: make(chan struct{}), now: time.Now, after: time.After, limit: global, projects: make(map[int64]*projectQueue)}
}

// submit admits a batch atomically so repeated pages and overlapping polls
// cannot enqueue another writer. The submitting pass owns the returned jobs.
func (s *scheduler) submit(ctx context.Context, d dispatcher, items []candidate) []*job {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.submitLocked(ctx, d, items)
}

func (s *scheduler) submitLocked(ctx context.Context, d dispatcher, items []candidate) []*job {
	if len(items) == 0 || ctx.Err() != nil {
		return nil
	}
	if p, ok := s.settings[d.p.ID]; ok {
		if d.observations.stale() || !p.cfg.SamePolicy(d.cfg) {
			return nil
		}
		d.observations = p.observations
	}
	q := s.projects[d.p.ID]
	if q == nil {
		limit := d.cfg.Scheduler.Project
		if p, ok := s.settings[d.p.ID]; ok {
			limit = p.cfg.Scheduler.Project
		}
		q = &projectQueue{backoff: make(map[int64]*job), limit: limit, seen: make(map[int64]bool), stops: make(map[int64]context.CancelFunc)}
		s.projects[d.p.ID] = q
	}
	var jobs []*job
	for _, item := range items {
		held, reserved := q.seen[item.issue.Number]
		if reserved && !held {
			continue
		}
		j := &job{candidate: item, ctx: ctx, d: d, done: make(chan struct{})}
		jobs = append(jobs, j)
		if held && item.tracked != nil && item.tracked.Reason == terminationUnconfirmed {
			// Borrow the quarantined reservation for reads only. The task
			// remains excluded from dispatch even after observing a merge.
			q.seen[item.issue.Number] = false
			go func() {
				j.result, j.err = d.process(ctx, &item, 0)
				s.mu.Lock()
				q.seen[item.issue.Number] = true
				close(j.done)
				s.mu.Unlock()
			}()
			continue
		}
		if held {
			j.err = agent.ErrTerminationUnconfirmed
			close(j.done)
			continue
		}
		j.ctx, q.stops[item.issue.Number] = context.WithCancel(ctx)
		q.seen[item.issue.Number] = false
		if t := item.tracked; t != nil && t.Backoff.Attempt > 0 {
			j.attempt = t.Backoff.Attempt
			if delay := time.UnixMilli(t.Backoff.DueMillis).Sub(s.now()); item.workerRetry() && delay > 0 {
				j.wake = make(chan struct{})
				q.backoff[item.issue.Number] = j
				go s.retry(q, j, delay)
				continue
			}
		}
		s.enqueue(q, j)
	}
	s.fill()
	return jobs
}

func (s *scheduler) enqueue(q *projectQueue, j *job) {
	if s.quarantined >= s.limit || q.quarantined >= q.limit {
		j.err = agent.ErrTerminationUnconfirmed
		s.finish(q, j)
		return
	}
	if len(q.pending) == 0 && q.active < q.limit {
		s.ready = append(s.ready, q)
	}
	if j.order == 0 {
		s.nextOrder++
		j.order = s.nextOrder
	}
	// A refresh may span other admissions. Restore the original position
	// relative to surviving jobs, not a potentially stale slice index.
	i := len(q.pending)
	for i > 0 && q.pending[i-1].order > j.order {
		i--
	}
	q.pending = slices.Insert(q.pending, i, j)
}

// Rotate runnable projects after each admission. Saturated projects
// rejoin at the back when one of their workers returns.
func (s *scheduler) fill() {
	for s.active < s.limit && len(s.ready) > 0 {
		// A live refresh keeps both queue positions. Skip the snapshot
		// until it is current, without preventing other work from starting.
		project, index := 0, -1
		for ; project < len(s.ready); project++ {
			index = slices.IndexFunc(s.ready[project].pending, func(j *job) bool { return !j.refreshing })
			if index >= 0 {
				break
			}
		}
		if index < 0 {
			return
		}
		q := s.ready[project]
		copy(s.ready[1:project+1], s.ready[:project])
		s.ready[0] = nil
		s.ready = s.ready[1:]
		j := q.pending[index]
		copy(q.pending[1:index+1], q.pending[:index])
		q.pending[0] = nil
		q.pending = q.pending[1:]
		s.active++
		q.active++
		if len(q.pending) > 0 && q.active < q.limit {
			s.ready = append(s.ready, q)
		}
		go s.execute(q, j)
	}
}

func (s *scheduler) execute(q *projectQueue, j *job) {
	defer s.complete(q, j)
	if j.err = j.ctx.Err(); j.err == nil {
		j.result, j.err = j.d.process(j.ctx, &j.candidate, j.attempt)
		if errors.Is(j.err, errRetryObservation) && j.tracked != nil {
			if _, err := s.saveBackoff(j.ctx, j.d, *j.tracked, j.attempt, j.tracked.Pending); err != nil {
				j.err = err
			}
		}
	}
}

func (s *scheduler) complete(q *projectQueue, j *job) {
	s.mu.Lock()
	// Only the current run can lose a slot. A later observation may
	// report the same stored block without launching any process.
	if errors.Is(j.err, agent.ErrTerminationUnconfirmed) {
		// Report a committed block normally. Keep any persistence error.
		if j.result.Phase == "Blocked" {
			j.err = nil
		}
		s.quarantine(q, j)
		s.mu.Unlock()
		return
	}
	if q.active == q.limit && len(q.pending) > 0 {
		s.ready = append(s.ready, q)
	}
	s.active--
	q.active--
	if !errors.Is(j.err, errRetryObservation) {
		s.finish(q, j)
		s.fill()
		s.mu.Unlock()
		return
	}

	// Keep the task key, but let another project run throughout backoff.
	// Re-enter through normal admission and reload the original snapshot
	// before repeating any platform reads.
	delay := retryDelay(j.d.cfg.Execution.RetryInterval, j.attempt)
	j.attempt++
	j.wake = make(chan struct{})
	q.backoff[j.issue.Number] = j
	s.fill()
	s.mu.Unlock()
	s.retry(q, j, delay)
}

func (s *scheduler) saveBackoff(ctx context.Context, d dispatcher, t store.Task, attempt int, pendingWorker bool) (time.Time, error) {
	limit := d.cfg.Execution.MaxRetries
	if t.Backoff.Attempt > 0 {
		limit = min(limit, t.Backoff.MaxRetries)
	}
	due := s.now().Add(retryDelay(d.cfg.Execution.RetryInterval, attempt))
	// Shutdown must not erase a completed transient read.
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return due, d.db.SaveBackoff(finish, t, attempt+1, limit, due, pendingWorker)
}

func (s *scheduler) retry(q *projectQueue, j *job, delay time.Duration) {
	select {
	case <-j.ctx.Done():
	case <-j.d.observations.done():
	case <-j.wake:
	case <-s.after(delay):
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(q.backoff, j.issue.Number)
	if j.err = j.ctx.Err(); j.err != nil {
		s.finish(q, j)
		return
	}
	if j.d.observations.stale() {
		j.err = store.ErrStale
		s.finish(q, j)
		return
	}
	j.order = 0 // a worker retry rejoins at the back of the queue
	s.enqueue(q, j)
	s.fill()
}

// No exit confirmation is available after a failed reap. Keep both
// counters and the task reservation for the lifetime of this scheduler.
// Fail queues that can never make progress instead of stranding callers.
func (s *scheduler) quarantine(q *projectQueue, j *job) {
	q.stops[j.issue.Number]()
	delete(q.stops, j.issue.Number)
	q.seen[j.issue.Number] = true
	q.quarantined++
	s.quarantined++
	close(j.done)
	s.drainQuarantined()
}

func (s *scheduler) drainQuarantined() {
	for _, p := range s.projects {
		if s.quarantined < s.limit && p.quarantined < p.limit {
			continue
		}
		for _, pending := range p.pending {
			pending.err = agent.ErrTerminationUnconfirmed
			s.finish(p, pending)
		}
		p.pending = nil
	}
	s.ready = slices.DeleteFunc(s.ready, func(p *projectQueue) bool { return len(p.pending) == 0 })
}

func (s *scheduler) finish(q *projectQueue, j *job) {
	q.stops[j.issue.Number]()
	delete(q.stops, j.issue.Number)
	delete(q.seen, j.issue.Number)
	if len(q.seen) == 0 {
		delete(s.projects, j.d.p.ID)
	}
	close(j.done)
}

func (s *scheduler) cancelPending(project int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.projects[project]
	if q == nil {
		return
	}
	q.pending = slices.DeleteFunc(q.pending, func(j *job) bool {
		if j.ctx.Err() == nil {
			return false
		}
		j.err = j.ctx.Err()
		s.finish(q, j)
		return true
	})
	if len(q.pending) == 0 {
		s.ready = slices.DeleteFunc(s.ready, func(p *projectQueue) bool { return p == q })
	}
}

func (s *scheduler) schedule(ctx context.Context, d dispatcher, items []candidate) ([]Result, error) {
	s.mu.Lock()
	limit := s.limit
	s.mu.Unlock()
	if limit < 1 || d.cfg.Scheduler.Project < 1 {
		return nil, errors.New("scheduler limits must be positive")
	}
	if d.live != nil {
		return d.live.observe(ctx, s, d, items)
	}
	return s.wait(ctx, d.p.ID, s.admit(ctx, d, items))
}

// Collect in discovery order and join every worker, including on cancellation.
func (s *scheduler) wait(ctx context.Context, projectID int64, jobs []*job) ([]Result, error) {
	var results []Result
	var errs []error
	cancelled := ctx.Done()
	for _, j := range jobs {
		select {
		case <-j.done:
		case <-cancelled:
			s.cancelPending(projectID)
			cancelled = nil
			<-j.done
		}
		if j.err != nil {
			errs = append(errs, j.err)
		} else {
			results = append(results, j.result)
		}
	}
	if ctx.Err() != nil {
		return results, ctx.Err()
	}
	return results, errors.Join(errs...)
}

func retryDelay(interval time.Duration, attempt int) time.Duration {
	shift := min(attempt, 4)
	return min(interval, time.Duration(math.MaxInt64)>>shift) << shift
}
