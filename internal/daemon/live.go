package daemon

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/xiefenga/batonic/internal/store"
)

// Only the project's polling goroutine touches jobs. Completion channels
// allow a pass to collect finished runs without waiting for slower siblings.
type liveProjectPoll struct {
	jobs map[int64]*job
	log  *slog.Logger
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
		if j := p.jobs[number]; j != nil {
			// Never reconcile a live process. A queued follow-up, however,
			// may have been superseded by a new verdict or human merge.
			if item.tracked == nil || item.tracked.Pending || !s.withdraw(j) {
				continue
			}
			delete(p.jobs, number)
		}
		r, err := p.observeTask(ctx, s, d, &item)
		if err != nil {
			errs = append(errs, err)
		} else {
			results = append(results, r)
		}
	}
	return results, errors.Join(errs...)
}

func (p *liveProjectPoll) observeTask(ctx context.Context, s *scheduler, d dispatcher, item *candidate) (Result, error) {
	reader := d
	reader.queueRun = func(t store.Task) {
		next := candidate{issue: item.issue, tracked: &t}
		for _, j := range s.submit(ctx, d, []candidate{next}) {
			p.jobs[t.Issue] = j
		}
	}
	for attempt := 0; ; attempt++ {
		r, err := reader.process(ctx, item, attempt)
		if !errors.Is(err, errRetryObservation) {
			return r, err
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-d.observations.done():
			return Result{}, store.ErrStale
		case <-s.after(retryDelay(d.cfg.Execution.RetryInterval, attempt)):
		}
	}
}

// Withdraw only jobs still waiting for admission. Once fill has handed a
// job to a worker, that worker owns its reservation through retries and reap.
func (s *scheduler) withdraw(j *job) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.projects[j.d.p.ID]
	if q == nil {
		return false
	}
	i := slices.Index(q.pending, j)
	if i < 0 {
		return false
	}
	q.pending = slices.Delete(q.pending, i, i+1)
	if len(q.pending) == 0 {
		s.ready = slices.DeleteFunc(s.ready, func(p *projectQueue) bool { return p == q })
	}
	j.err = store.ErrStale
	s.finish(q, j)
	return true
}
