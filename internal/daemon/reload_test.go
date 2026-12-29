package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/zalando/go-keyring"
)

func writeSetting(t *testing.T, home, name, data string) {
	t.Helper()
	path := filepath.Join(home, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestReloadAdmission(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := offlineProject(t)
	other := anotherProject(t, d)
	for _, p := range []dispatcher{d, other} {
		if err := d.db.SetEnabled(ctx, p.p.Path, true); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := d.db.Enabled(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s := newScheduler(d.cfg.Scheduler.Global)
	global, err := config.Load(d.home, 0)
	if err != nil {
		t.Fatal(err)
	}
	s.settings, err = readSettings(ctx, d.db, d.home, paths, global)
	if err != nil {
		t.Fatal(err)
	}
	d.policy = s.policy(d.db, d.p.ID, d.p.Path, d.cfg)
	d.source = queueSource{&offlineSource{target: "main", baseline: strings.Repeat("a", 40)}}
	started := make(chan int64, 3)
	release := make(chan struct{})
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		started <- task.Issue
		select {
		case <-ctx.Done():
		case <-release:
		}
		return nil, errors.New("offline")
	}
	jobs := s.submit(ctx, d, []candidate{queuedIssue(1), queuedIssue(2), queuedIssue(3)})
	defer func() {
		cancel()
		s.cancelPending(d.p.ID)
		for _, j := range jobs {
			receive(t, j.done)
		}
	}()
	first := receive(t, started)
	receive(t, started)
	var applied int
	reload := func() bool { return s.reload(ctx, d.db, d.home, paths, func(config.Settings) { applied++ }) }
	writeSetting(t, d.home, "config.yaml", "scheduler: {max_concurrent_runs: 1, max_concurrent_runs_per_project: 1, poll_interval: 5s}")
	writeSetting(t, d.home, "projects/2/config.yaml", "agents: {codex: {command: secret}}")
	if reload() || applied != 0 || s.limit != 4 {
		t.Fatal("partly applied invalid project")
	}
	writeSetting(t, d.home, "projects/2/config.yaml", "{}")
	writeSetting(t, d.home, "prompts/repair.md", "{{.Secret}}")
	if reload() || applied != 0 {
		t.Fatal("invalid prompt accepted")
	}
	if err := os.Remove(filepath.Join(d.home, "prompts/repair.md")); err != nil {
		t.Fatal(err)
	}
	_, changed := s.snapshot(d.p.ID)
	if !reload() || applied != 1 {
		t.Fatal("valid settings rejected")
	}
	receive(t, changed)
	// Release one known job by cancelling its context. One active run
	// already fills the reduced capacity.
	s.mu.Lock()
	s.projects[d.p.ID].stops[first]()
	s.mu.Unlock()
	receive(t, jobs[first-1].done)
	s.mu.Lock()
	q := s.projects[d.p.ID]
	ok := s.active == 1 && q.limit == 1 && s.limit == 1 && len(q.pending) == 1
	s.mu.Unlock()
	if !ok {
		t.Fatal("admitted above reduced limit")
	}
	release <- struct{}{}
	if receive(t, started) != 3 {
		t.Fatal("lost queued work")
	}
	release <- struct{}{}
	receive(t, jobs[2].done)
	if err := d.db.SetEnabled(ctx, other.p.Path, false); err != nil {
		t.Fatal(err)
	}
	if reload() || applied != 1 {
		t.Fatal("adopted changed registrations")
	}
}

func TestTaskSettingsAfterRestart(t *testing.T) {
	ctx := t.Context()
	d, g, _ := pollingTask(t)
	d = reopenPoll(t, d)
	task := recoveryTask(t, d)
	if len(task.SettingsDigest) != 64 || !d.compatible(ctx, task) {
		t.Fatal("missing task settings")
	}
	for _, change := range []string{
		"coding: {model: another}",
		"review: {session: fresh}",
		"review: {model: other}",
		"agents: {codex: {command: changed}}",
		"agents: {codex: {command: codex-acp, env: {KEY: secret}}}",
		"agents: {codex: {command: codex-acp, config_options: {mode: full}}}",
		"workspace: {root: elsewhere}",
	} {
		writeSetting(t, d.home, "config.yaml", change)
		next := d
		var err error
		next.cfg, err = config.Load(d.home, d.p.ID)
		if err != nil || next.compatible(ctx, task) || d.compatible(ctx, task) {
			t.Fatal("accepted changed policy", err)
		}
	}
	writeSetting(t, d.home, "config.yaml", "scheduler: {max_concurrent_runs: 1}")
	if !d.compatible(ctx, task) {
		t.Fatal("scheduler changed task choices")
	}
	stale := d
	stale.p.ReviewerID++
	if stale.compatible(ctx, task) {
		t.Fatal("stale binding")
	}
	legacy := task
	legacy.SettingsDigest = ""
	if d.compatible(ctx, legacy) {
		t.Fatal("adopted unknown previous settings")
	}
	writeSetting(t, d.home, "prompts/review.md", "private change")
	// Observation remains available until a review is due.
	if _, err := store.ReadDashboard(ctx, d.home, 42); err != nil {
		t.Fatal(err)
	}
	if current := recoveryTask(t, d); current.Version != task.Version {
		t.Fatal("dashboard changed the task")
	}
	g.r.Verdict = ""
	out, err := d.run(ctx, 42, Resume{})
	if err != nil || len(out) != 1 || out[0].Reason != "configuration" || recoveryTask(t, d).RunID != task.RunID {
		t.Fatal(out, err)
	}
}

func TestPromptDriftDuringTurn(t *testing.T) {
	d, c := acceptanceFixture(t, "main")
	var guard *turnGuard
	start := d.start
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		peer, err := start(ctx, task)
		guard = &turnGuard{coder: peer, d: d, run: task}
		return guard, err
	}
	c.after = func(*offlineCoder) {
		writeSetting(t, d.home, "prompts/coding.md", "changed prompt")
		if guard.allowToken(t.Context()) {
			t.Error("changed prompt authorized write")
		}
		if err := os.Remove(filepath.Join(d.home, "prompts/coding.md")); err != nil {
			t.Error(err)
		}
		if guard.allowToken(t.Context()) {
			t.Error("restored stale authorization")
		}
	}
	out, err := d.run(t.Context(), 42, Resume{})
	if err != nil || len(out) != 1 || out[0].Reason != "authorization" || c.turns != 1 {
		t.Fatal(out, err)
	}
}

func TestCredentialRotation(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	d := schedulerLabProject(t, offlineProject(t))
	p := d.lab.project
	key := p.Token("Coder")
	if err := key.Set("old"); err != nil {
		t.Fatal(err)
	}
	d.credentials = tokenCheck(p, "Coder", "old")
	task, _, err := d.claimTask(t.Context(), 42)
	if err != nil || !d.compatible(t.Context(), task) {
		t.Fatal("initial binding", err)
	}
	if err := key.Set("replacement"); err != nil {
		t.Fatal(err)
	}
	if d.compatible(t.Context(), task) {
		t.Fatal("cached credential accepted")
	}
	d.credentials = tokenCheck(p, "Coder", "replacement")
	if !d.compatible(t.Context(), task) {
		t.Fatal("rotated credential changed task choices")
	}
}

func TestReloadWaitsForPass(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := offlineProject(t)
	if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	paths := map[int64]string{d.p.ID: d.p.Path}
	s := newScheduler(1)
	var err error
	s.settings, err = readSettings(ctx, d.db, d.home, paths, d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	entered, release, done := make(chan struct{}, 2), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		s.pollProject(ctx, d.p.ID, d.p.Path, time.Hour, slog.New(slog.DiscardHandler), func(ctx context.Context, _ int64, _ string) (dispatcher, error) {
			entered <- struct{}{}
			select {
			case <-ctx.Done():
			case <-release:
			}
			return dispatcher{}, store.ErrStale
		})
	}()
	receive(t, entered)
	for range 2 {
		if !s.reload(ctx, d.db, d.home, paths, func(config.Settings) {}) {
			t.Fatal("reload failed")
		}
	}
	if len(entered) != 0 {
		t.Fatal("overlapping passes")
	}
	release <- struct{}{}
	receive(t, entered)
	cancel()
	receive(t, done)
}
