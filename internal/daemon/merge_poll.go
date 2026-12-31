package daemon

import (
	"context"
	"errors"
	"sync"

	"github.com/xiefenga/batonic/internal/store"
)

// pollMerges follows the ordinary tracking pass. Reuse its observations so
// conflict recovery, retry deadlines and agent admission have one owner.
func (s *scheduler) pollMerges(ctx context.Context, d dispatcher, results []Result, open mergeFactory) error {
	if d.db == nil || ctx.Err() != nil {
		return ctx.Err()
	}
	// Only successful, current observations may authorize either path.
	// A retry can return the previous display state with a matching version.
	var fresh []Result
	for _, r := range results {
		if r.observedVersion == 0 || r.Phase != "AwaitingMerge" || r.PullRequest <= 0 {
			continue
		}
		if d.live != nil {
			if _, retry := d.live.retries[r.Issue]; retry {
				continue
			}
		}
		fresh = append(fresh, r)
	}
	var refreshErr error
	if d.observations.stale() {
		fresh = nil
	} else if s.refreshAutoMerges != nil {
		refreshErr = s.refreshAutoMerges(ctx, d, fresh)
		if refreshErr != nil {
			fresh = nil
		}
	}
	targets, err := d.db.MergeTargets(ctx, d.p.ID)
	if err != nil || len(targets) == 0 {
		return errors.Join(refreshErr, err)
	}
	ready := make(map[int64]Result)
	for _, r := range fresh {
		ready[r.Issue] = r
	}
	// Bound provider work independently of agent capacity.
	jobs := make(chan int, len(targets))
	errs := make([]error, len(targets))
	for i := range targets {
		jobs <- i
	}
	close(jobs)
	var workers sync.WaitGroup
	for range min(4, len(targets)) {
		workers.Go(func() {
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				errs[i] = s.pollMergeTarget(ctx, d, targets[i], ready, open)
			}
		})
	}
	workers.Wait()
	return errors.Join(append(errs, refreshErr, ctx.Err())...)
}

func (s *scheduler) pollMergeTarget(ctx context.Context, d dispatcher, target string, ready map[int64]Result, open mergeFactory) error {
	rows, err := d.db.WaitingMerges(ctx, d.p.ID, target)
	if err != nil {
		return err
	}
	confirmed := make(map[int64]store.WaitingMerge)
	for _, row := range rows {
		if seen := ready[row.Issue]; seen.PullRequest == row.Write.PullRequest.Number && seen.observedVersion == row.Version {
			confirmed[row.TaskID] = row
		}
	}
	var authorize MergeAuthorization
	if len(confirmed) > 0 {
		authorize = func(ctx context.Context, t store.Task) (string, bool) {
			row, ok := confirmed[t.ID]
			p := row.Write.PullRequest
			// Reservation consumes the row and advances this exact version by one.
			if !ok || ctx.Err() != nil || d.observations.stale() || t.ProjectID != d.p.ID || t.Issue != row.Issue || t.PullRequest != p.Number || t.Branch != p.Branch || t.Target != p.Target || t.HeadSHA != p.HeadSHA || t.CoderID != row.Write.Identity.CoderID || (t.Version != row.Version && t.Version != row.Version+1) {
				return "", false
			}
			if row.Automatic {
				if s.authorizeAutoMerge == nil {
					return "", false
				}
				return s.authorizeAutoMerge(ctx, d.db, d.home, t, row.ConsentRevision)
			}
			return s.confirmMergePolicy(ctx, d.home, t)
		}
	}
	service, err := open(ctx, d.db, d.home, d.p.ID, authorize)
	if err != nil {
		return err
	}
	if authorize == nil {
		return s.withMergeTarget(ctx, d.p, target, service, func(context.Context) error { return nil })
	}
	return s.dispatchWaitingMerge(ctx, d, service, target, confirmed)
}
