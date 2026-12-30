package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

// Graphs live for one observation of one registered host and numeric project.
// Bound traversal even if the provider keeps returning new issue identities.
const maxDependencyIssues = 64

func unavailable(n int64) string { return fmt.Sprintf("evidence unavailable #%d", n) }

func (d dispatcher) dependencyWait(ctx context.Context, i platform.Issue, target string) (string, error) {
	queue := []platform.Dependency{{Number: i.Number, ID: i.ID}}
	ids := map[int64]int64{i.Number: i.ID}
	edges := map[int64][]int64{}
	reason := ""
	for pos := 0; pos < len(queue); pos++ {
		n := queue[pos].Number
		links, err := d.source.Blockers(ctx, d.p.Repository, n)
		if err != nil {
			return unavailable(n), err
		}
		if pos == 0 && i.BlockedBy > 0 {
			visible := map[int64]bool{}
			for _, link := range links {
				visible[link.ID] = true
			}
			if len(visible) < i.BlockedBy {
				return unavailable(n), nil
			}
		}
		for _, link := range links {
			if link.External {
				reason = fmt.Sprintf("external dependency #%d", link.Number)
				continue
			}
			edges[n] = append(edges[n], link.Number)
			if id, seen := ids[link.Number]; seen {
				if id != 0 && id != link.ID {
					return unavailable(link.Number), nil
				}
				continue
			}
			if len(queue) >= maxDependencyIssues {
				return unavailable(n), nil
			}
			ids[link.Number] = link.ID
			queue = append(queue, link)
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
		claimed, created, err := d.claimTask(ctx, i.Number)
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

// Submit ready work before sleeping on transient reads. Keep result order
// and join admitted jobs on cancellation, including during backoff.
func (s *scheduler) admit(ctx context.Context, d dispatcher, items []candidate) []*job {
	jobs := make([]*job, len(items))
	var pending []int
	for index := range items {
		pending = append(pending, index)
	}
	for attempt := 0; len(pending) > 0; attempt++ {
		var ready []candidate
		indices := map[int64]int{}
		var retry []int
		for _, index := range pending {
			item := items[index]
			r, err := d.screen(ctx, item, attempt)
			if errors.Is(err, errRetryObservation) {
				retry = append(retry, index)
				continue
			}
			if err == nil && r.Phase == "" {
				indices[item.issue.Number] = index
				ready = append(ready, item)
				continue
			}
			j := &job{result: r, err: err, done: make(chan struct{})}
			close(j.done)
			jobs[index] = j
		}
		for _, j := range s.submit(ctx, d, ready) {
			jobs[indices[j.issue.Number]] = j
		}
		pending = retry
		if len(retry) > 0 {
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
