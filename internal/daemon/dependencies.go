package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

// Graphs live for one observation of one registered host and numeric project.
// Bound traversal even if the provider keeps returning new issue identities.
const maxDependencyIssues = 64

const dependencyReaders = 4

func unavailable(n int64) string { return fmt.Sprintf("evidence unavailable #%d", n) }

func (d dispatcher) dependencyWait(ctx context.Context, i platform.Issue, target string) (string, error) {
	queue := []platform.Dependency{{Number: i.Number, ID: i.ID, BlockedBy: i.BlockedBy}}
	index := map[int64]int{i.Number: 0}
	edges := map[int64][]int64{}
	reason := ""
	for pos := 0; pos < len(queue); pos++ {
		n := queue[pos].Number
		links, err := d.source.Blockers(ctx, d.p.Repository, n)
		if err != nil {
			return unavailable(n), err
		}
		visible := map[int64]bool{}
		for _, link := range links {
			visible[link.ID] = true
			if link.External {
				reason = fmt.Sprintf("external dependency #%d", link.Number)
				continue
			}
			edges[n] = append(edges[n], link.Number)
			if k, seen := index[link.Number]; seen {
				id := queue[k].ID
				if id != 0 && id != link.ID {
					return unavailable(link.Number), nil
				}
				queue[k].BlockedBy = max(queue[k].BlockedBy, link.BlockedBy)
				continue
			}
			if len(queue) >= maxDependencyIssues {
				return unavailable(n), nil
			}
			index[link.Number] = len(queue)
			queue = append(queue, link)
		}
		queue[pos].VisibleBlockers = len(visible)
	}
	// A later fan-in edge may report more blockers for an already visited node.
	for _, node := range queue {
		if node.VisibleBlockers < node.BlockedBy {
			return unavailable(node.Number), nil
		}
	}
	if cycle := workflow.DependencyCycle(i.Number, edges); cycle != "" {
		return cycle, nil
	}
	if reason != "" || len(queue) == 1 {
		return reason, nil
	}
	if target == "" {
		var err error
		target, err = d.codingTarget(ctx, i)
		if errors.Is(err, errTarget) {
			return "", errTarget
		}
		if err != nil {
			return unavailable(i.Number), err
		}
	}
	for _, ref := range queue[1:] {
		changes, err := d.source.ClosingChanges(ctx, d.p.Repository, ref)
		if err != nil {
			return unavailable(ref.Number), err
		}
		if wait := workflow.DeliveryWait(ref.Number, target, changes); wait != "" {
			return wait, nil
		}
	}
	return "", nil
}

func (d dispatcher) waitFor(ctx context.Context, t store.Task, reason string) (Result, error) {
	saved, err := d.observations.commit(func() (store.Task, error) { return d.db.WaitForDependency(ctx, t, reason) })
	return result(saved), err
}

// Before taking capacity, screen new and recovered claims. Never traverse
// links for a running task or treat a dependency as an issue trigger.
func (d dispatcher) screen(ctx context.Context, item candidate, attempt int) (Result, error) {
	if item.resume != (Resume{}) {
		return Result{}, nil
	}
	i := item.issue
	t := item.tracked
	if t != nil {
		if !t.Pending || t.Paused || t.Cancelled {
			return Result{}, nil
		}
		var err error
		i, err = d.pendingIssue(ctx, *t)
		if err != nil {
			return d.pendingFailure(ctx, *t, err, attempt)
		}
	}
	if !i.Eligible {
		return Result{}, nil
	}
	return d.screenIssue(ctx, i, t, attempt)
}

func (d dispatcher) screenIssue(ctx context.Context, i platform.Issue, t *store.Task, attempt int) (Result, error) {
	lookup, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	reason, err := d.dependencyWait(lookup, i, "")
	if platform.Retryable(err) && attempt < d.cfg.Execution.MaxRetries {
		return Result{}, errRetryObservation
	}
	if reason == "" {
		return Result{}, nil
	}
	if t == nil {
		claimed, created, err := d.claimTask(ctx, i.Number, i.ID)
		if err != nil {
			return Result{}, err
		}
		if !created {
			return result(claimed), nil
		}
		t = &claimed
		_ = d.db.SaveTitle(ctx, d.p.ID, i.Number, i.Title)
	}
	return d.waitFor(ctx, *t, reason)
}

// Screen independently of coding capacity. Submit each ready job as soon as
// its reads finish, but retain discovery order for the caller. A worker only
// writes its own result index and all workers exit before the next attempt.
func (s *scheduler) admit(ctx context.Context, d dispatcher, items []candidate) []*job {
	jobs := make([]*job, len(items))
	submit := func(index int) {
		if started := s.submit(ctx, d, items[index:index+1]); len(started) > 0 {
			jobs[index] = started[0]
		}
	}
	var pending []int
	for index, item := range items {
		if item.tracked != nil && !item.tracked.Pending || item.resume != (Resume{}) {
			submit(index)
		} else {
			pending = append(pending, index)
		}
	}
	for attempt := 0; len(pending) > 0; attempt++ {
		work := make(chan int, len(pending))
		for _, index := range pending {
			work <- index
		}
		close(work)
		retry := make([]bool, len(items))
		var workers sync.WaitGroup
		for range min(dependencyReaders, len(pending)) {
			workers.Go(func() {
				for index := range work {
					if ctx.Err() != nil || d.observations.stale() {
						return
					}
					r, err := d.screen(ctx, items[index], attempt)
					switch {
					case errors.Is(err, errRetryObservation):
						retry[index] = true
					case err == nil && r.Phase == "":
						submit(index)
					default:
						j := &job{result: r, err: err, done: make(chan struct{})}
						close(j.done)
						jobs[index] = j
					}
				}
			})
		}
		workers.Wait()
		pending = slices.DeleteFunc(pending, func(index int) bool { return !retry[index] })
		if len(pending) > 0 {
			select {
			case <-ctx.Done():
				pending = nil
			case <-d.observations.done():
				pending = nil
			case <-s.after(retryDelay(d.cfg.Execution.RetryInterval, attempt)):
			}
		}
	}
	return slices.DeleteFunc(jobs, func(j *job) bool { return j == nil })
}
