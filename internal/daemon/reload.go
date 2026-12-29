package daemon

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"sync"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/prompt"
	"github.com/xiefenga/batonic/internal/store"
)

// One lifetime per accepted dispatch policy. A limits-only reload leaves
// pending observations and their retry budgets intact.
type observationPolicy struct {
	mu      sync.RWMutex
	expired chan struct{}
}

func (p *observationPolicy) done() <-chan struct{} {
	if p == nil {
		return nil
	}
	return p.expired
}

func (p *observationPolicy) stale() bool {
	select {
	case <-p.done():
		return true
	default:
		return false
	}
}

// Serialize only the local transaction with invalidation. Never hold the
// lock over platform calls or process supervision. Manual polls already
// hold the exclusive account lock and have no live policy.
func (p *observationPolicy) commit(write func() (store.Task, error)) (store.Task, error) {
	if p != nil {
		p.mu.RLock()
		defer p.mu.RUnlock()
		if p.stale() {
			return store.Task{}, store.ErrStale
		}
	}
	return write()
}

type projectSettings struct {
	observations *observationPolicy
	cfg          config.Settings
	versions     map[string][32]byte
	github       store.Project
	gitlab       store.GitLabProject
}

// Build the entire replacement outside admission. A reload cannot enable a
// new checkout or replace a registration under a running project worker.
func readSettings(ctx context.Context, db *store.Store, home string, paths map[int64]string, global config.Settings) (map[int64]projectSettings, error) {
	enabled, err := db.Enabled(ctx)
	if err != nil || !maps.Equal(enabled, paths) {
		return nil, store.ErrStale
	}
	projects := make(map[int64]projectSettings, len(paths))
	versions := make(map[bool]map[string][32]byte)
	for id, path := range paths {
		var p projectSettings
		p.cfg, err = global.ForProject(home, id)
		if err != nil {
			return nil, err
		}
		p.gitlab, err = db.FindGitLab(ctx, path)
		if errors.Is(err, store.ErrNotFound) {
			p.github, err = db.Find(ctx, path)
		}
		if err != nil || p.github.ID != id && p.gitlab.ID != id {
			return nil, store.ErrStale
		}
		lab := p.gitlab.ID != 0
		if versions[lab] == nil {
			versions[lab], err = prompt.Versions(home, lab)
			if err != nil {
				return nil, err
			}
		}
		p.versions = versions[lab]
		p.observations = &observationPolicy{expired: make(chan struct{})}
		projects[id] = p
	}
	return projects, nil
}

func (s *scheduler) snapshot(id int64) (projectSettings, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings[id], s.changed
}

func (s *scheduler) reload(ctx context.Context, db *store.Store, home string, paths map[int64]string, logging func(config.Settings)) bool {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	global, err := config.Load(home, 0)
	if err != nil {
		return false
	}
	projects, err := readSettings(ctx, db, home, paths, global)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	for id, p := range projects {
		old := s.settings[id]
		if old.observations == nil || old.github != p.github || old.gitlab != p.gitlab {
			return false
		}
	}
	for id, p := range projects {
		old := s.settings[id]
		if old.cfg.SamePolicy(p.cfg) && maps.Equal(old.versions, p.versions) {
			p.observations = old.observations
			projects[id] = p
			continue
		}
		old.observations.mu.Lock()
		close(old.observations.expired)
		old.observations.mu.Unlock()
		if q := s.projects[id]; q != nil {
			for _, j := range q.pending {
				j.err = store.ErrStale
				s.finish(q, j)
			}
			q.pending = nil
		}
	}
	logging(global)
	s.settings = projects
	s.limit = global.Scheduler.Global
	s.ready = nil
	for id, q := range s.projects {
		q.limit = projects[id].cfg.Scheduler.Project
		if len(q.pending) > 0 && q.active < q.limit {
			s.ready = append(s.ready, q)
		}
	}
	s.drainQuarantined()
	s.fill()
	close(s.changed)
	s.changed = make(chan struct{})
	return true
}

// Manual polls use current files under the exclusive lock. Live passes also
// require a match with the accepted snapshot and continued enablement.
func (s *scheduler) policy(db *store.Store, id int64, path string, cfg config.Settings) func(context.Context, map[string][32]byte) bool {
	return func(ctx context.Context, versions map[string][32]byte) bool {
		enabled, err := db.Enabled(ctx)
		p, _ := s.snapshot(id)
		return err == nil && enabled[id] == path && p.cfg.SamePolicy(cfg) && maps.Equal(p.versions, versions)
	}
}

func (p projectSettings) matches(t Target) bool {
	return reflect.DeepEqual(p.cfg, t.Settings) && (p.gitlab.ID != 0 && p.gitlab == t.GitLab || p.github.ID != 0 && p.github == t.GitHub)
}
