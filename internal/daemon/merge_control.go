package daemon

import (
	"context"
	"errors"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func mergeFailure(err error) ipc.MergeResult {
	if errors.Is(err, ErrMergeUncertain) {
		return ipc.MergeResult{State: "uncertain"}
	}
	reason, ok := MergeRefusalReason(err)
	if errors.Is(err, store.ErrStale) {
		reason = "Task or settings changed. Refresh status and preview again."
	} else if !ok {
		reason = "Check the Merger registration, permissions and current project settings."
	}
	return ipc.MergeResult{State: "refused", Reason: reason}
}

type mergeFactory func(context.Context, *store.Store, string, int64, MergeAuthorization) (MergeService, error)

// reconcileMerges only reads the platform. A failed observation leaves its
// reservation intact and must not prevent other requests from progressing.
func reconcileMerges(ctx context.Context, d dispatcher, open mergeFactory) error {
	targets, err := d.db.MergeTargets(ctx, d.p.ID)
	if err != nil || len(targets) == 0 {
		return err
	}
	service, err := open(ctx, d.db, d.home, d.p.ID, nil)
	if err != nil {
		return err
	}
	var failures error
	for _, target := range targets {
		intents, err := d.db.UnresolvedMerges(ctx, d.p.ID, target)
		if err != nil {
			return errors.Join(failures, err)
		}
		for _, intent := range intents {
			if ctx.Err() != nil {
				return errors.Join(failures, ctx.Err())
			}
			if _, err := service.ReconcileIntent(ctx, intent); err != nil {
				failures = errors.Join(failures, err)
			}
		}
	}
	return failures
}

type mergeControls struct {
	db        *store.Store
	home      string
	scheduler *scheduler
	prepare   mergeFactory
}

func (c mergeControls) current(ctx context.Context, m ipc.MergeTarget, reserving bool) (store.Task, MergeService, error) {
	var none MergeService
	t, err := c.db.Task(ctx, m.Project, m.Issue)
	if err != nil {
		return store.Task{}, none, store.ErrStale
	}
	if _, ok := c.scheduler.confirmMerge(ctx, c.home, m, t, false); !ok {
		return store.Task{}, none, store.ErrStale
	}
	svc, err := c.prepare(ctx, c.db, c.home, m.Project, func(ctx context.Context, current store.Task) (string, bool) {
		return c.scheduler.confirmMerge(ctx, c.home, m, current, reserving)
	})
	if err != nil {
		return store.Task{}, none, err
	}
	if svc.Store != c.db || svc.Identity.Host != m.Host || svc.Identity.Repository != m.Repository || svc.Observe == nil || m.GitLab != (m.Host != "github.com") {
		return store.Task{}, none, store.ErrStale
	}
	return t, svc, nil
}

func (c mergeControls) preview(ctx context.Context, m ipc.MergeTarget) (ipc.MergeResult, ipc.MergeSubmit) {
	task, svc, err := c.current(ctx, m, false)
	if err != nil {
		return mergeFailure(err), nil
	}
	confirmation, err := svc.Readiness(ctx, task)
	if err != nil {
		return mergeFailure(err), nil
	}
	p := confirmation.Preview()
	return ipc.MergeResult{State: "ready", Method: p.Method, Checks: p.Checks, Queue: p.Queue}, func(ctx context.Context) ipc.MergeResult {
		_, fresh, err := c.current(ctx, m, true)
		if err != nil {
			return mergeFailure(err)
		}
		err = fresh.Submit(ctx, confirmation)
		if err != nil && !errors.Is(err, ErrMergeUncertain) {
			return mergeFailure(err)
		}
		intent, readErr := c.db.MergeIntent(ctx, m.Task)
		if readErr != nil || intent.Version != m.Version+1 || intent.Head != m.Head || intent.Target != m.Target || intent.PullRequest != m.Change || intent.Method != p.Method || intent.Queue != p.Queue || err != nil && intent.State == "pending" {
			return ipc.MergeResult{State: "uncertain"}
		}
		return ipc.MergeResult{State: intent.State}
	}
}
