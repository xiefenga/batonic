package daemon

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strings"

	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

// Enqueue records an explicitly accepted confirmation. Callers must never
// enqueue on readiness alone. The target tip may advance, the head may not.
func (s MergeService) Enqueue(ctx context.Context, c MergeConfirmation, targetSHA string) error {
	if s.Store == nil || c.write.Identity != s.Identity || c.generation != s.generation {
		return store.ErrStale
	}
	return s.Store.WaitForMerge(ctx, c.task, c.write, targetSHA, c.generation)
}

// EnqueueAutomatic pins a previously verified consent decision to this head.
func (s MergeService) EnqueueAutomatic(ctx context.Context, c MergeConfirmation, targetSHA string, revision int64) error {
	if s.Store == nil || c.write.Identity != s.Identity || c.generation != s.generation {
		return store.ErrStale
	}
	return s.Store.WaitForAutomaticMerge(ctx, c.task, c.write, targetSHA, c.generation, revision)
}

// dispatchWaitingMerge runs outside agent capacity. Only requests matched by the
// current tracking pass are eligible. No queue row authorizes sync.
func (s *scheduler) dispatchWaitingMerge(ctx context.Context, d dispatcher, service MergeService, target string, confirmed map[int64]store.WaitingMerge) error {
	if d.db != service.Store || confirmed == nil || d.source == nil || service.Observe == nil {
		return store.ErrStale
	}
	return s.withMergeTarget(ctx, d.p, target, service, func(ctx context.Context) error {
		tip, err := d.source.BranchSHA(ctx, d.p.Repository, target)
		if err != nil {
			return err
		}
		if _, err := hex.DecodeString(tip); err != nil || len(tip) != 40 || strings.Trim(tip, "0") == "" {
			return store.ErrStale
		}
		var candidates []store.Task
		requests := make([]store.WaitingMerge, 0, len(confirmed))
		for _, req := range confirmed {
			requests = append(requests, req)
		}
		slices.SortFunc(requests, func(a, b store.WaitingMerge) int { return cmp.Compare(a.Issue, b.Issue) })
		for _, req := range requests {
			task, err := d.db.Task(ctx, d.p.ID, req.Issue)
			if err != nil {
				return err
			}
			if req.Generation != service.generation || task.ID != req.TaskID || task.Version != req.Version || task.Target != target || task.HeadSHA != req.Write.PullRequest.HeadSHA {
				continue
			}
			c, err := service.Readiness(ctx, task)
			if err != nil {
				if _, refused := MergeRefusalReason(err); refused || errors.Is(err, store.ErrStale) {
					continue
				}
				return err
			}
			if c.targetSHA != tip {
				return store.ErrStale
			}
			if c.write != req.Write {
				// Readiness verified the current queue policy. Retire only
				// an automatic request whose sole difference is queue use.
				updated := req.Write
				updated.Queue = c.write.Queue
				if req.Automatic && updated == c.write {
					if _, err := d.db.WithdrawWaitingMerge(ctx, task, req); err != nil {
						return err
					}
				}
				continue
			}
			candidates = append(candidates, task)
		}
		next, err := d.nextLocalMerge(ctx, target, candidates)
		if err != nil || next == nil {
			return err
		}
		now, err := d.source.BranchSHA(ctx, d.p.Repository, target)
		if err != nil {
			return err
		}
		if now != tip {
			return store.ErrStale
		}
		// Repeat the dependency and tip checks inside the service's final
		// observation, after reserving the intent and before its conditional write.
		observe := service.Observe
		service.Observe = func(ctx context.Context, t store.Task) (workflow.MergeEvidence, error) {
			e, err := observe(ctx, t)
			if err != nil {
				return e, err
			}
			matched, err := d.nextLocalMerge(ctx, target, []store.Task{t})
			if err != nil {
				return e, err
			}
			now, err := d.source.BranchSHA(ctx, d.p.Repository, target)
			if err != nil {
				return e, err
			}
			if matched == nil || now != tip || e.TargetSHA != tip {
				return e, store.ErrStale
			}
			return e, nil
		}
		req := confirmed[next.ID]
		return service.submit(ctx, MergeConfirmation{task: *next, write: req.Write, generation: req.Generation}, &req)
	})
}
