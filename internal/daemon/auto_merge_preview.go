package daemon

import (
	"context"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

func (s *scheduler) previewAutoMerge(ctx context.Context, db *store.Store, home string, m ipc.MergeTarget) (ipc.MergeResult, ipc.MergeSubmit) {
	stale := ipc.MergeResult{State: "refused", Reason: "Task or policy changed. Refresh status and preview again."}
	read := func(ctx context.Context) (store.Task, bool) {
		rows, err := store.ReadStatus(ctx, home, true, m.Issue)
		if err != nil || m.Unique && len(rows) != 1 {
			return store.Task{}, false
		}
		for _, r := range rows {
			if r.ID == m.Task && r.Version == m.Version && r.ProjectID == m.Project && r.Host == m.Host && r.Repository == m.Repository && r.GitLab == m.GitLab && r.HeadSHA == m.Head && r.Target == m.Target && r.PullRequest == m.Change {
				t, err := db.Task(ctx, m.Project, m.Issue)
				return t, err == nil && t.ID == m.Task && t.Version == m.Version && t.HeadSHA == m.Head && t.Target == m.Target && t.PullRequest == m.Change
			}
		}
		return store.Task{}, false
	}
	task, ok := read(ctx)
	if !ok {
		return stale, nil
	}
	cfg, err := config.Load(home, m.Project)
	if err != nil {
		return stale, nil
	}
	choice, generation, err := db.AutoMergeConsent(ctx, task)
	if err != nil {
		return stale, nil
	}
	scope := workflow.AutoMergeScope{ProjectID: m.Project, TaskID: m.Task, PullRequest: m.Change, Target: m.Target, Method: cfg.Merge.Method}
	on := choice.Consents(cfg.Merge.Mode, scope)
	current := "Current task policy off"
	if on {
		current = "Current task policy auto"
	}
	decision := m.Consent
	if decision == "toggle" {
		decision = "on"
		if on {
			decision = "off"
		}
	}
	if decision != "on" && decision != "off" {
		return stale, nil
	}
	eligible := func(t store.Task) bool {
		if !cfg.Current(home, m.Project) {
			return false
		}
		if decision == "off" {
			return true
		}
		p, _ := s.snapshot(m.Project)
		return !t.Paused && !t.Cancelled && !t.Revoked && t.Phase != "Done" && p.observations != nil && !p.observations.stale() && p.cfg.SamePolicy(cfg)
	}
	if !eligible(task) {
		return stale, nil
	}
	return ipc.MergeResult{State: "ready", Decision: decision, Policy: cfg.Merge.Mode, Method: cfg.Merge.Method, Checks: current}, func(ctx context.Context) ipc.MergeResult {
		latest, ok := read(ctx)
		if !ok || !eligible(latest) || db.SetAutoMergeConsent(ctx, latest, generation, cfg.Merge.Method, decision == "on") != nil {
			return stale
		}
		if decision == "off" {
			return ipc.MergeResult{State: s.withdrawTask(ctx, db, home, latest.ID)}
		}
		return ipc.MergeResult{State: "enabled"}
	}
}
