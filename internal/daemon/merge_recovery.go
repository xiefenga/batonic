package daemon

import (
	"context"
	"errors"

	"github.com/xiefenga/batonic/internal/store"
)

// withMergeTarget serializes recovery and the subsequent refresh/dispatch
// pass. The database, not the in-memory reservation, guards the gap between
// polls and across daemon restarts. A pass may submit at most one new write.
func (s *scheduler) withMergeTarget(ctx context.Context, p project, target string, service MergeService, pass func(context.Context) error) error {
	id := service.Identity
	if service.Store == nil || p.ID <= 0 || target == "" || id.Host != p.Host || id.RepositoryID != p.RepositoryID || id.Repository != p.Repository || id.CoderID != p.CoderID || id.ReviewerID != p.ReviewerID {
		return store.ErrStale
	}
	release, ok := s.tryMergeTarget(p, target)
	if !ok {
		return nil
	}
	defer release()
	if err := service.Store.MergeRegistration(ctx, p.ID, id); err != nil {
		return err
	}
	intents, err := service.Store.UnresolvedMerges(ctx, p.ID, target)
	if err != nil {
		return err
	}
	var failures error
	waiting := false
	for _, intent := range intents {
		if ctx.Err() != nil {
			return errors.Join(failures, ctx.Err())
		}
		state, err := service.ReconcileIntent(ctx, intent)
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		if state != "merged" && state != "rejected" {
			waiting = true
		}
	}
	if waiting || failures != nil {
		return failures
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return pass(ctx)
}
