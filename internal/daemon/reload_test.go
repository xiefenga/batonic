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
	"github.com/xiefenga/batonic/internal/platform"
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
	d.credentials = tokenCheck(t.Context(), p, "Coder", "old")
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
	d.credentials = tokenCheck(t.Context(), p, "Coder", "replacement")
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

type heldRevision struct {
	*gates
	entered, release chan struct{}
}

func (h heldRevision) ObservePullRequest(ctx context.Context, repo string, issue, pr, reviewer int64, target, branch string) (platform.Revision, error) {
	close(h.entered)
	select {
	case <-ctx.Done():
		return platform.Revision{}, ctx.Err()
	case <-h.release:
	}
	return h.gates.ObservePullRequest(ctx, repo, issue, pr, reviewer, target, branch)
}

func liveProject(t *testing.T, d dispatcher, settings string) (*scheduler, dispatcher, func(string)) {
	t.Helper()
	ctx := t.Context()
	if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	paths := map[int64]string{d.p.ID: d.p.Path}
	writeSetting(t, d.home, "config.yaml", settings)
	global, err := config.Load(d.home, 0)
	if err != nil {
		t.Fatal(err)
	}
	s := newScheduler(global.Scheduler.Global)
	s.settings, err = readSettings(ctx, d.db, d.home, paths, global)
	if err != nil {
		t.Fatal(err)
	}
	d.cfg = s.settings[d.p.ID].cfg
	d.policy = s.policy(d.db, d.p.ID, d.p.Path, d.cfg)
	return s, d, func(next string) {
		t.Helper()
		writeSetting(t, d.home, "config.yaml", next)
		if !s.reload(ctx, d.db, d.home, paths, func(config.Settings) {}) {
			t.Fatal("reload failed")
		}
	}
}

func TestReloadInvalidatesObservations(t *testing.T) {
	const limit = "scheduler: {max_concurrent_runs: 1}\n"
	for _, stage := range []string{"queued", "backoff", "observing", "repair limit"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d, g, task := pollingTask(t)
			s, d, reload := liveProject(t, d, limit+"ci: {mode: disabled}\nrepair: {max_rounds: 0}")
			entered, release := make(chan struct{}), make(chan struct{})
			var busy *job
			switch stage {
			case "queued":
				other := d
				other.source = queueSource{d.source.(*offlineSource)}
				other.start = func(ctx context.Context, _ store.Task) (coder, error) {
					close(entered)
					select {
					case <-ctx.Done():
					case <-release:
					}
					return nil, errors.New("offline")
				}
				busy = s.submit(ctx, other, []candidate{queuedIssue(43)})[0]
				receive(t, entered)
			case "backoff":
				d.remote = &flakyRevision{gates: g, failures: []error{platform.ErrTransient}}
				s.after = func(time.Duration) <-chan time.Time { close(entered); return nil }
			default:
				if stage == "repair limit" {
					g.r.Verdict = "CHANGES_REQUESTED"
				}
				d.remote = heldRevision{g, entered, release}
			}
			j := s.submit(ctx, d, []candidate{{issue: queuedIssue(42).issue, tracked: &task}})[0]
			if busy == nil {
				receive(t, entered)
			}
			reload(limit + "ci: {mode: required}")
			close(release)
			if busy != nil {
				receive(t, busy.done)
			}
			receive(t, j.done)
			if !errors.Is(j.err, store.ErrStale) || recoveryTask(t, d).Version != task.Version {
				t.Fatal("obsolete observation persisted", j.result, j.err)
			}
			// A fresh pass owns the issue again and must wait for required CI.
			d.remote = g
			g.r.Verdict = "APPROVED"
			g.ci.State = "pending"
			current, _ := s.snapshot(d.p.ID)
			d.cfg = current.cfg
			d.policy = s.policy(d.db, d.p.ID, d.p.Path, d.cfg)
			results, err := s.pass(ctx, d, 42, Resume{})
			if err != nil || len(results) != 1 || results[0].Phase != "Reviewing" || g.calls != 1 {
				t.Fatal(results, err, g.calls)
			}
		})
	}
}

func TestReloadFailedLoadInterval(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := offlineProject(t)
	s, d, reload := liveProject(t, d, "scheduler: {poll_interval: 1s}")
	delays := make(chan time.Duration, 1)
	tick := make(chan time.Time)
	s.after = func(delay time.Duration) <-chan time.Time { delays <- delay; return tick }
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.pollProject(ctx, d.p.ID, d.p.Path, time.Second, slog.New(slog.DiscardHandler), func(context.Context, int64, string) (dispatcher, error) {
			return dispatcher{}, errors.New("verification unavailable")
		})
	}()
	if delay := receive(t, delays); delay != 2*time.Second {
		t.Fatal(delay)
	}
	writeSetting(t, d.home, "projects/1/config.yaml", "scheduler: {poll_interval: 1h}")
	reload("scheduler: {poll_interval: 10s}")
	if delay := receive(t, delays); delay != 2*time.Hour {
		t.Fatal(delay)
	}
	tick <- time.Now()
	if delay := receive(t, delays); delay != 4*time.Hour {
		t.Fatal(delay)
	}
	cancel()
	receive(t, done)
}
