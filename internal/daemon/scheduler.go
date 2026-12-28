package daemon

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

// Share one scheduler across concurrent project passes. Only admitted tasks
// get goroutines. The mutex protects admission, never storage or remote calls.
type scheduler struct {
	mu            sync.Mutex
	limit, active int
	projects      map[int64]*projectQueue
	ready         []*projectQueue
}

type projectQueue struct {
	limit, active int
	pending       []*job
	seen          map[int64]bool // queued and running issues
}

type candidate struct {
	issue   platform.Issue
	tracked *store.Task
	resume  Resume
}

type job struct {
	candidate
	ctx    context.Context
	d      dispatcher
	done   chan struct{}
	result Result
	err    error
}

func newScheduler(global int) *scheduler {
	return &scheduler{limit: global, projects: make(map[int64]*projectQueue)}
}

// submit admits a batch atomically so repeated pages and overlapping polls
// cannot enqueue another writer. The submitting pass owns the returned jobs.
func (s *scheduler) submit(ctx context.Context, d dispatcher, items []candidate) []*job {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(items) == 0 || ctx.Err() != nil {
		return nil
	}
	q := s.projects[d.p.ID]
	if q == nil {
		q = &projectQueue{limit: d.cfg.Scheduler.Project, seen: make(map[int64]bool)}
		s.projects[d.p.ID] = q
	}
	var jobs []*job
	for _, item := range items {
		if q.seen[item.issue.Number] {
			continue
		}
		q.seen[item.issue.Number] = true
		j := &job{candidate: item, ctx: ctx, d: d, done: make(chan struct{})}
		jobs = append(jobs, j)
		if len(q.pending) == 0 && q.active < q.limit {
			s.ready = append(s.ready, q)
		}
		q.pending = append(q.pending, j)
	}
	s.fill()
	return jobs
}

// Rotate runnable projects after each admission. Saturated projects
// rejoin at the back when one of their workers returns.
func (s *scheduler) fill() {
	for s.active < s.limit && len(s.ready) > 0 {
		q := s.ready[0]
		s.ready[0] = nil
		s.ready = s.ready[1:]
		j := q.pending[0]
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
	defer func() {
		// Dispatch returns only after agent shutdown and persistence.
		s.mu.Lock()
		defer s.mu.Unlock()
		if q.active == q.limit && len(q.pending) > 0 {
			s.ready = append(s.ready, q)
		}
		s.active--
		q.active--
		s.finish(q, j)
		s.fill()
	}()
	if j.err = j.ctx.Err(); j.err == nil {
		j.result, j.err = j.d.process(j.ctx, j.candidate)
	}
}

func (s *scheduler) finish(q *projectQueue, j *job) {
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
	if s.limit < 1 || d.cfg.Scheduler.Project < 1 {
		return nil, errors.New("scheduler limits must be positive")
	}
	return s.wait(ctx, d.p.ID, s.submit(ctx, d, items))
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
