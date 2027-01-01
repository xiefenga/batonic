package daemon

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

// Target contains one locally verified registration and its effective settings.
type Target struct {
	GitHub   store.Project
	GitLab   store.GitLabProject
	Settings config.Settings
}

// Serve polls a snapshot of enabled projects until cancellation. The caller
// holds the user lock and supplies the same local checks as explicit polling.
func Serve(ctx context.Context, db *store.Store, home string, cfg config.Settings, log *slog.Logger, endpoint ipc.Endpoint, logging func(config.Settings), prepare func(context.Context, *store.Store, string, string) (Target, error)) error {
	if err := db.ExpireMessages(ctx); err != nil {
		return err
	}
	paths, err := db.Enabled(ctx)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return errors.New("no enabled projects")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := newScheduler(cfg.Scheduler.Global)
	s.installAutoMerge(NewMergeService)
	s.settings, err = readSettings(ctx, db, home, paths, cfg)
	if err != nil {
		return err
	}
	server, err := endpoint.Listen(ctx)
	if err != nil {
		return err
	}
	server.SetReload(home, func(request context.Context) bool {
		ok := s.reload(request, db, home, paths, logging)
		if ok {
			log.Info("daemon.reloaded")
		} else {
			log.Error("daemon.reload_failed")
		}
		return ok
	})
	var active sync.Map
	server.Activity = func(limit int) ipc.Activity { return sampleActivity(&active, limit) }
	done := make(chan error, 1)

	log.Info("daemon.started")
	defer log.Info("daemon.stopped")
	load := func(ctx context.Context, id int64, path string) (dispatcher, error) {
		target, err := prepare(ctx, db, home, path)
		if err != nil {
			return dispatcher{}, err
		}
		settings := target.Settings
		accepted, _ := s.snapshot(id)
		if !accepted.matches(target) {
			return dispatcher{}, errors.New("registration or settings changed")
		}
		if p := target.GitLab; p.ID == id && p.Path == path {
			if p.AllowHTTP {
				log.Warn("daemon.gitlab_http", "project_id", uint64(id))
			}
			d, err := gitLabDispatcher(ctx, db, p, home, settings)
			d.policy = s.policy(db, id, path, settings)
			d.activities = &active
			return d, err
		}
		if p := target.GitHub; p.ID == id && p.Path == path {
			return githubDispatcher(db, p, home, settings, &active, s.policy(db, id, path, settings))
		}
		return dispatcher{}, errors.New("registration changed")
	}
	server.SetMessage(home, func(ctx context.Context, m ipc.Message) error {
		r := m.Target
		path := paths[r.Project]
		if path == "" {
			return store.ErrStale
		}
		d, err := load(ctx, r.Project, path)
		if err != nil {
			return store.ErrStale
		}
		t, err := db.Task(ctx, r.Project, r.Issue)
		if err != nil || t.Recipient() != r || t.Turns >= d.cfg.Execution.MaxTurns || !d.compatible(ctx, t) {
			return store.ErrStale
		}
		activity, ok := active.Load(t.ActivityID())
		if !ok || activity.(func() runActivity)() == inactive {
			return store.ErrStale
		}
		return db.QueueMessage(ctx, r, m.Instruction)
	})
	// Status must not open the keychain or contact the provider. Use the
	// accepted registration for local checks. Submission still uses load.
	preview := func(_ context.Context, id int64, path string) (dispatcher, error) {
		p, _ := s.snapshot(id)
		d := dispatcher{db: db, home: home, cfg: p.cfg, policy: s.policy(db, id, path, p.cfg)}
		switch {
		case p.github.ID == id && p.github.Path == path:
			d.p, d.registration = githubProject(p.github), &p.github
		case p.gitlab.ID == id && p.gitlab.Path == path:
			d.p, d.lab = gitLabProject(p.gitlab), &gitLabSource{project: p.gitlab}
		default:
			return dispatcher{}, store.ErrStale
		}
		return d, nil
	}
	merges := mergeControls{db: db, home: home, scheduler: s, prepare: NewMergeService}
	server.SetMerge(home, merges.preview)
	server.SetRetryCheck(home, func(ctx context.Context, c ipc.Control) bool {
		r, err := s.retryAdmission(ctx, db, c, preview, true)
		return err == nil && !r.Queued
	})
	server.SetRetry(home, func(ctx context.Context, c ipc.Control) (ipc.RetryResult, error) {
		return s.requestRetry(ctx, db, c, load)
	})
	server.SetAutoMerge(func(ctx context.Context, m ipc.MergeTarget) (ipc.MergeResult, ipc.MergeSubmit) {
		return s.previewAutoMerge(ctx, db, home, m)
	})
	server.SetControl(home, func(request context.Context, c ipc.Control) error {
		return s.control(request, db, c, load)
	})
	go func() { done <- server.Serve(ctx, cancel, db, len(paths)) }()
	s.runProjects(ctx, paths, cfg.Scheduler.Poll, log, load)
	cancel()
	return <-done
}

type runActivity uint8

const (
	inactive runActivity = iota
	prompting
	recovering
	verifying
	waiting
)

func sampleActivity(activities *sync.Map, limit int) ipc.Activity {
	var sample ipc.Activity
	activities.Range(func(key, value any) bool {
		id := key.(string)
		switch value.(func() runActivity)() {
		case recovering:
			sample.Recovering = append(sample.Recovering, id)
		case prompting:
			sample.Active = append(sample.Active, id)
		case verifying:
			sample.Verifying = append(sample.Verifying, id)
		case waiting:
			sample.Waiting = append(sample.Waiting, id)
		default:
			return true
		}
		limit--
		return limit > 0
	})
	return sample
}

// The run owns the entry until its turn loop exits, before process cleanup.
func (d dispatcher) clearActivity(id string) {
	if d.activities != nil {
		d.activities.Delete(id)
	}
}

func (d dispatcher) waitForTurn(ctx context.Context, t store.Task) {
	if d.activities == nil || t.Turns == 0 {
		return
	}
	if id := t.ActivityID(); id != "" {
		d.activities.Store(id, func() runActivity {
			if ctx.Err() != nil {
				return inactive
			}
			return waiting
		})
	}
}

type projectLoader func(context.Context, int64, string) (dispatcher, error)

func (s *scheduler) runProjects(ctx context.Context, paths map[int64]string, interval time.Duration, log *slog.Logger, load projectLoader) {
	var workers sync.WaitGroup
	for id, path := range paths {
		workers.Go(func() {
			s.pollProject(ctx, id, path, interval, log, load)
		})
	}
	workers.Wait()
}

// A project has one observation loop. Skip missed intervals on slow reads.
func (s *scheduler) pollProject(ctx context.Context, id int64, path string, interval time.Duration, log *slog.Logger, load projectLoader) {
	live := newLiveProjectPoll(log)
	defer func() {
		s.cancelPending(id)
		for _, j := range live.jobs {
			<-j.done
		}
	}()
	delay := interval
	failures := 0
	for ctx.Err() == nil {
		started := s.now()
		accepted, changed := s.snapshot(id)
		if accepted.cfg.Scheduler.Poll > 0 {
			delay = accepted.cfg.Scheduler.Poll
		}
		log.Debug("daemon.poll_started", "project_id", uint64(id))
		d, err := load(ctx, id, path)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			live.collect()
			d.live = live
			d.observations = accepted.observations
			delay = d.cfg.Scheduler.Poll
			var results []Result
			results, err = s.pass(ctx, d, 0, Resume{})
			// Discovery and tracking errors can accompany successful reads.
			// pollMerges checks freshness separately for each issue.
			// Retry merge work on the next poll without delaying
			// discovery or unrelated issues when the Merger is unavailable.
			if mergeErr := s.pollMerges(ctx, d, results, NewMergeService); mergeErr != nil && ctx.Err() == nil {
				log.Warn("daemon.merge_reconciliation_failed", "project_id", uint64(id))
			}
			for _, r := range results {
				if r.Phase == "Blocked" {
					log.Warn("daemon.task_blocked", "project_id", uint64(id))
					break
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		wait := delay
		if err != nil {
			log.Error("daemon.poll_failed", "project_id", uint64(id))
			failures = min(failures+1, 4)
			for range failures {
				if wait > math.MaxInt64/2 {
					break
				}
				wait *= 2
			}
		} else {
			failures = 0
			if elapsed := s.now().Sub(started); elapsed < delay {
				wait -= elapsed
			}
		}
		if err == nil && !live.discoveryDue.IsZero() {
			wait = min(wait, live.discoveryDue.Sub(s.now()))
		}
		if d.live != nil {
			d.live = nil
			live.wait(ctx, s, d, changed, wait)
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
			failures = 0
		case <-s.after(wait):
		}
	}
}
