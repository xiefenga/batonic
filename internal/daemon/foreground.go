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
func Serve(ctx context.Context, db *store.Store, home string, cfg config.Settings, log *slog.Logger, endpoint ipc.Endpoint, prepare func(context.Context, *store.Store, string, string) (Target, error)) error {
	paths, err := db.Enabled(ctx)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return errors.New("no enabled projects")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	server, err := endpoint.Listen(ctx)
	if err != nil {
		return err
	}
	var active sync.Map
	server.Active = func() []string {
		var ids []string
		active.Range(func(k, _ any) bool { ids = append(ids, k.(string)); return true })
		return ids
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, cancel, db, len(paths)) }()
	log.Info("daemon.started")
	defer log.Info("daemon.stopped")
	newScheduler(cfg.Scheduler.Global).runProjects(ctx, paths, cfg.Scheduler.Poll, log, func(ctx context.Context, id int64, path string) (dispatcher, error) {
		target, err := prepare(ctx, db, home, path)
		if err != nil {
			return dispatcher{}, err
		}
		settings := target.Settings
		if settings.Scheduler.Global != cfg.Scheduler.Global {
			return dispatcher{}, errors.New("global limit changed")
		}
		attach := func(d dispatcher, err error) (dispatcher, error) { d.prompts = &active; return d, err }
		if p := target.GitLab; p.ID == id && p.Path == path {
			if p.AllowHTTP {
				log.Warn("daemon.gitlab_http", "project_id", uint64(id))
			}
			return attach(gitLabDispatcher(ctx, db, p, home, settings))
		}
		if p := target.GitHub; p.ID == id && p.Path == path {
			return attach(githubDispatcher(db, p, home, settings))
		}
		return dispatcher{}, errors.New("registration changed")
	})
	cancel()
	return <-done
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

// Wait after each complete pass so a slow project never overlaps itself.
func (s *scheduler) pollProject(ctx context.Context, id int64, path string, interval time.Duration, log *slog.Logger, load projectLoader) {
	delay := interval
	failures := 0
	for ctx.Err() == nil {
		log.Debug("daemon.poll_started", "project_id", uint64(id))
		d, err := load(ctx, id, path)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			delay = d.cfg.Scheduler.Poll
			var results []Result
			results, err = s.pass(ctx, d, 0, Resume{})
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
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
