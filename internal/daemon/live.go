package daemon

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/xiefenga/batonic/internal/store"
)

// Only the project's polling goroutine touches jobs. Completion channels
// allow a pass to collect finished runs without waiting for slower siblings.
type liveProjectPoll struct {
	wake    chan struct{}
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

type liveRead struct {
	item           candidate
	index, attempt int
	queued         *job
	next           *store.Task
	result         Result
	err            error
}

func (r *liveRead) run(ctx context.Context, d dispatcher) {
	if ctx.Err() != nil || d.observations.stale() {
		r.err = errors.Join(ctx.Err(), store.ErrStale)
		return
	}
	d.queueRun = func(t store.Task) {
		// The admitted worker starts its own checks after screening.
		t.Backoff = store.Backoff{}
		r.next = &t
	}
	r.result, r.err = d.process(ctx, &r.item, r.attempt)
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
		}
		results[read.index] = r
	}
	for _, item := range items {
		if ctx.Err() != nil || d.observations.stale() {
			return results, errors.Join(ctx.Err(), store.ErrStale)
		}
		number := item.issue.Number
		attempt := 0
		if t := item.tracked; t != nil && !item.retry && t.Backoff.Attempt > 0 {
			attempt = t.Backoff.Attempt
			if _, ok := p.retries[number]; !ok && !s.reserved(d.p.ID, number) {
				p.retries[number] = readRetry{item: item, policy: d.observations, attempt: t.Backoff.Attempt, due: time.UnixMilli(t.Backoff.DueMillis)}
			}
		}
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
		// A persisted retry can launch an agent. Never execute it as an
		// inline read or refresh it into an ordinary follow-up.
		if item.retry {
			for _, j := range s.submit(ctx, d, []candidate{item}) {
				p.jobs[number] = j
			}
			continue
		}
		queued := p.jobs[number]
		if queued == nil {
			// IPC workers belong to the scheduler, outside this poll's jobs.
			// Do not mistake a live retry for an orphaned run.
			if s.reserved(d.p.ID, number) {
				continue
			}
		} else {
			if item.tracked == nil || item.tracked.Pending || !s.beginRefresh(queued) {
				continue
			}
			item.order = queued.order
		}
		read := &liveRead{item: item, index: len(results), attempt: attempt, queued: queued}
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

func (s *scheduler) reserved(project, issue int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q := s.projects[project]; q != nil {
		quarantined, held := q.seen[issue]
		return held && !quarantined
	}
	return false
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
	if !errors.Is(read.err, errRetryObservation) {
		return read.result, read.err
	}
	due, err := s.saveBackoff(ctx, d, *item.tracked, read.attempt)
	if err != nil {
		return Result{}, err
	}
	p.retries[number] = readRetry{
		item: item, policy: d.observations, attempt: read.attempt + 1,
		due: due,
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
		if !p.waitUntil(ctx, s, d.p.ID, changed, next, poll) {
			return
		}
		now := s.now()
		if !now.Before(poll) {
			return
		}
		var due []candidate
		for _, retry := range p.retries {
			if !retry.due.After(now) {
				d.observations = retry.policy
				due = append(due, retry.item)
			}
		}
		results, err := p.observe(ctx, s, d, due)
		if err != nil {
			p.log.Error("daemon.poll_failed", "project_id", uint64(d.p.ID))
		}
		for _, r := range results {
			if r.Phase == "Blocked" {
				p.log.Warn("daemon.task_blocked", "project_id", uint64(d.p.ID))
			}
		}
	}
}

// Only while the polling goroutine sleeps may IPC advance a deadline.
// Transfer ownership back under the same lock before inspecting retries.
func (p *liveProjectPoll) waitUntil(ctx context.Context, s *scheduler, project int64, changed <-chan struct{}, next, poll time.Time) bool {
	s.mu.Lock()
	p.wake = make(chan struct{}, 1)
	s.sleeping[project] = p
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.sleeping, project)
		s.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return false
	case <-changed:
		return false
	case <-p.wake:
		return true
	case <-s.after(next.Sub(s.now())):
		return !next.Equal(poll)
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
