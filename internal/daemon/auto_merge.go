package daemon

import (
	"context"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

// The queue pins the exact revision and method. Generation zero denotes
// inherited consent. Positive generations name a single task decision.
func (s *scheduler) autoMergeAuthorized(ctx context.Context, db *store.Store, home string, task store.Task, generation int64) (string, bool) {
	if task.Phase != "AwaitingMerge" || task.Paused || task.Pending || task.Revoked || task.Cancelled || generation < 0 {
		return "", false
	}
	accepted, _ := s.snapshot(task.ProjectID)
	cfg, err := config.Load(home, task.ProjectID)
	if err != nil || accepted.observations == nil || !accepted.cfg.SamePolicy(cfg) {
		return "", false
	}
	enabled, err := db.Enabled(ctx)
	if err != nil || enabled[task.ProjectID] == "" {
		return "", false
	}
	choice, revision, err := db.AutoMergeConsent(ctx, task)
	if err != nil || revision != generation || accepted.observations.stale() {
		return "", false
	}
	scope := workflow.AutoMergeScope{ProjectID: task.ProjectID, TaskID: task.ID, PullRequest: task.PullRequest, Target: task.Target, Method: cfg.Merge.Method}
	if !choice.Consents(cfg.Merge.Mode, scope) {
		return "", false
	}
	return scope.Method, true
}

func (s *scheduler) installAutoMerge(open mergeFactory) {
	s.authorizeAutoMerge = s.autoMergeAuthorized
	s.refreshAutoMerges = func(ctx context.Context, d dispatcher, results []Result) error {
		if err := s.checkWithdrawals(ctx, d, open); err != nil {
			return err
		}
		targets, err := d.db.MergeTargets(ctx, d.p.ID)
		if err != nil {
			return err
		}
		waiting := make(map[int64]bool)
		for _, target := range targets {
			intents, err := d.db.UnresolvedMerges(ctx, d.p.ID, target)
			if err != nil {
				return err
			}
			for _, m := range intents {
				waiting[m.TaskID] = true
			}
			rows, err := d.db.WaitingMerges(ctx, d.p.ID, target)
			if err != nil {
				return err
			}
			for _, row := range rows {
				waiting[row.TaskID] = true
				if !row.Automatic {
					// Retain the exact confirmation until a successful reload
					// supersedes its mode or method. A failed read is not a change.
					accepted, _ := s.snapshot(d.p.ID)
					policy := accepted.cfg.Merge
					if policy.Mode == "confirm" && policy.Method == row.Write.Method {
						continue
					}
					if accepted.observations == nil || !accepted.cfg.Current(d.home, d.p.ID) || accepted.observations.stale() {
						continue
					}
				}
				task, err := d.db.Task(ctx, d.p.ID, row.Issue)
				if err != nil {
					return err
				}
				if row.Automatic {
					method, ok := s.autoMergeAuthorized(ctx, d.db, d.home, task, row.ConsentRevision)
					if ok && method == row.Write.Method {
						continue
					}
				}
				// Keep the task in waiting for this pass. Withdrawal advances
				// its version so admission needs a new observation.
				if _, err = d.db.WithdrawWaitingMerge(ctx, task, row); err != nil {
					return err
				}
			}
		}
		for _, r := range results {
			if r.Phase != "AwaitingMerge" || r.PullRequest <= 0 {
				continue
			}
			task, err := d.db.Task(ctx, d.p.ID, r.Issue)
			if err != nil {
				return err
			}
			if waiting[task.ID] || task.Version != r.observedVersion || task.PullRequest != r.PullRequest {
				continue
			}
			_, rev, err := d.db.AutoMergeConsent(ctx, task)
			if err != nil {
				return err
			}
			authorize := func(ctx context.Context, current store.Task) (string, bool) {
				if current.ID != task.ID || current.Version != task.Version || current.HeadSHA != task.HeadSHA || current.Target != task.Target {
					return "", false
				}
				return s.autoMergeAuthorized(ctx, d.db, d.home, current, rev)
			}
			method, allowed := authorize(ctx, task)
			if !allowed {
				continue
			}
			svc, err := open(ctx, d.db, d.home, d.p.ID, authorize)
			if err != nil {
				return err
			}
			c, err := svc.Readiness(ctx, task)
			if err != nil {
				if _, refused := MergeRefusalReason(err); refused {
					continue
				}
				return err
			}
			tip, err := d.source.BranchSHA(ctx, d.p.Repository, task.Target)
			if err != nil {
				return err
			}
			if c.targetSHA != tip {
				continue
			}
			if now, ok := authorize(ctx, task); !ok || now != method || c.Preview().Method != method {
				continue
			}
			if err = svc.EnqueueAutomatic(ctx, c, tip, rev); err != nil {
				return err
			}
			waiting[task.ID] = true
		}
		return nil
	}
}
