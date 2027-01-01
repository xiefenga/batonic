package daemon

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

// Only the project's polling goroutine touches jobs. Completion channels
// allow a pass to collect finished runs without waiting for slower siblings.
type liveProjectPoll struct {
	startupChecked bool
	discoveryDue   time.Time
	jobs           map[int64]*job
	retries        map[int64]readRetry
	log            *slog.Logger
}

type readRetry struct {
	item   candidate
	policy *observationPolicy
	saved  store.Retry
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

type liveRead struct {
	item   candidate
	index  int
	saved  store.Retry
	queued *job
	next   *store.Task
	result Result
	err    error
}

func (r *liveRead) run(ctx context.Context, d dispatcher) {
	if ctx.Err() != nil || d.observations.stale() {
		r.err = errors.Join(ctx.Err(), store.ErrStale)
		return
	}
	if r.saved.Limit > 0 {
		d.cfg.Execution.MaxRetries = min(d.cfg.Execution.MaxRetries, r.saved.Limit)
	}
	d.queueRun = func(t store.Task) { r.next = &t }
	r.result, r.err = d.process(ctx, &r.item, r.saved.Attempt)
}

func (p *liveProjectPoll) observe(ctx context.Context, s *scheduler, d dispatcher, items []candidate) ([]Result, error) {
	d.live = nil
	var results []Result
	var errs []error
	var pending []*liveRead
	finish := func(read *liveRead) {
		r, err := p.finishRead(ctx, s, d, read)
		if err != nil {
			errs = append(errs, err)
			// Retain display state, but never dispatch from a failed read.
			r.observedVersion = 0
		}
		results[read.index] = r
	}
	for _, item := range items {
		if ctx.Err() != nil || d.observations.stale() {
			return results, errors.Join(ctx.Err(), store.ErrStale)
		}
		number := item.issue.Number
		// SQLite owns the budget. The live map only indexes wakeups and
		// preserves the position of a queued follow-up across refreshes.
		previous := p.retries[number]
		delete(p.retries, number)
		var saved store.Retry
		if item.tracked != nil {
			var err error
			saved, err = d.db.ReadRetry(ctx, taskRetry(*item.tracked))
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if saved.Attempt > 0 {
				if previous.policy == d.observations && previous.saved.TaskID == saved.TaskID &&
					previous.saved.Version == saved.Version && previous.saved.Head == saved.Head {
					item.order = previous.item.order
				}
				if s.now().Before(saved.Due) {
					p.retries[number] = readRetry{item: item, policy: d.observations, saved: saved}
					continue
				}
				if !d.registered(ctx) {
					errs = append(errs, store.ErrStale)
					continue
				}
			}
		}
		queued := p.jobs[number]
		if item.tracked != nil && (item.tracked.RetryStep != "" || saved.Worker) {
			if queued == nil {
				for _, j := range s.submit(ctx, d, []candidate{item}) {
					p.jobs[number] = j
				}
			}
			continue
		}
		if queued != nil {
			if item.tracked == nil || item.tracked.Pending || !s.beginRefresh(queued) {
				continue
			}
			item.order = queued.order
		}
		read := &liveRead{item: item, index: len(results), saved: saved, queued: queued}
		results = append(results, Result{})
		if item.tracked == nil || item.tracked.Pending {
			pending = append(pending, read)
			continue
		}
		read.run(ctx, d)
		finish(read)
	}
	// Screen dependency graphs in parallel. Only this goroutine updates
	// reservations and retry deadlines, in completion order.
	screenLive(ctx, d, pending, finish)
	return results, errors.Join(errs...)
}

func screenLive(ctx context.Context, d dispatcher, pending []*liveRead, finish func(*liveRead)) {
	if len(pending) == 0 {
		return
	}
	work := make(chan *liveRead, len(pending))
	for _, read := range pending {
		work <- read
	}
	close(work)
	done := make(chan *liveRead)
	var workers sync.WaitGroup
	for range min(dependencyReaders, len(pending)) {
		workers.Go(func() {
			for read := range work {
				read.run(ctx, d)
				done <- read
			}
		})
	}
	for range pending {
		finish(<-done)
	}
	workers.Wait()
}

func (p *liveProjectPoll) finishRead(ctx context.Context, s *scheduler, d dispatcher, read *liveRead) (Result, error) {
	item := read.item
	number := item.issue.Number
	if read.queued != nil {
		if !s.finishRefresh(read.queued, d, read.next) {
			delete(p.jobs, number)
		}
	} else if read.next != nil {
		item.tracked = read.next
		for _, j := range s.submit(ctx, d, []candidate{item}) {
			p.jobs[number] = j
		}
	}
	var failure retryRead
	if !errors.As(read.err, &failure) {
		if read.err == nil && read.next == nil {
			read.err = d.finishObservation(ctx, read.saved)
		}
		return read.result, read.err
	}
	if read.saved.Limit > 0 {
		d.cfg.Execution.MaxRetries = min(d.cfg.Execution.MaxRetries, read.saved.Limit)
	}
	saved, _, err := s.plan(ctx, d, taskRetry(*item.tracked), read.saved.Attempt, failure)
	if err != nil {
		return Result{}, err
	}
	p.retries[number] = readRetry{item: item, policy: d.observations, saved: saved}
	return result(*item.tracked), nil
}

// Service earlier retry deadlines between regular passes without waking
// discovery or allocating a timer or goroutine for each tracked task.
func (p *liveProjectPoll) wait(ctx context.Context, s *scheduler, d dispatcher, changed <-chan struct{}, wait time.Duration) {
	s.mu.Lock()
	box := s.inbox(d.p.ID)
	s.mu.Unlock()
	now := s.now()
	poll := now.Add(wait)
	for {
		next := poll
		for number, retry := range p.retries {
			if retry.policy.stale() {
				delete(p.retries, number)
			} else if retry.saved.Due.Before(next) {
				next = retry.saved.Due
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
			return
		case <-box.ready:
			s.mu.Lock()
			issues := box.issues
			box.issues = make(map[int64]ipc.Control)
			s.mu.Unlock()
			p.collect()
			var due []candidate
			for issue, key := range issues {
				task, err := d.db.Task(ctx, d.p.ID, issue)
				if err == nil && task.Version == key.Version && task.ID == key.Task {
					due = append(due, candidate{issue: platform.Issue{Number: issue}, tracked: &task})
				}
			}
			_, err := p.observe(ctx, s, d, due)
			if err != nil {
				p.log.Error("daemon.poll_failed", "project_id", uint64(d.p.ID))
			}
			now = s.now()
			continue
		case <-s.after(next.Sub(now)):
		}
		if next.Equal(poll) {
			return
		}
		now = s.now()
		if !now.Before(poll) {
			return
		}
		var due []candidate
		for _, retry := range p.retries {
			if !retry.saved.Due.After(now) {
				d.observations = retry.policy
				due = append(due, retry.item)
			}
		}
		results, err := p.observe(ctx, s, d, due)
		if err != nil {
			p.log.Error("daemon.poll_failed", "project_id", uint64(d.p.ID))
		}
		now = s.now()
		for _, r := range results {
			if r.Phase == "Blocked" {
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
