package daemon

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

type batchSource struct{ queueSource }

func (batchSource) PollIssues(context.Context, string, []string) ([]platform.Issue, error) {
	return []platform.Issue{queuedIssue(1).issue, queuedIssue(2).issue, queuedIssue(3).issue, queuedIssue(3).issue}, nil
}

func TestForegroundMixedProjects(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a, g, _ := pollingTask(t)
	g.ci.State = "pending"
	a.cfg.Scheduler.Poll = time.Millisecond
	a.cfg.Scheduler.Global, a.cfg.Scheduler.Project = 4, 2
	b, c := schedulerLabProject(t, a), anotherProject(t, a)
	for _, d := range []dispatcher{a, b, c} {
		if err := a.db.SetEnabled(ctx, d.p.Path, true); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := a.db.Enabled(ctx)
	if err != nil || len(paths) != 3 {
		t.Fatal(paths, err)
	}

	starts := make(chan int64, 10)
	release := make(chan struct{})
	stopped := make(chan int64, 10)
	start := func(ctx context.Context, task store.Task) (coder, error) {
		starts <- task.ProjectID
		select {
		case <-ctx.Done():
		case <-release:
		}
		stopped <- task.ProjectID
		return nil, errors.New("offline failure")
	}
	b.lab.launch = func(_ dispatcher, ctx context.Context, task store.Task, _, _ string) (coder, error) {
		return start(ctx, task)
	}
	c.start = start
	b.source = batchSource{queueSource{&offlineSource{target: "main", baseline: strings.Repeat("a", 40)}}}
	c.source = b.source
	// A finishes a pending CI observation before B and C saturate all slots.
	// Its second pass stalls in preparation while C retries a failed load.
	waiting := make(chan struct{})
	failed := false
	s := newScheduler(a.cfg.Scheduler.Global)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runProjects(ctx, paths, a.cfg.Scheduler.Poll, slog.New(slog.DiscardHandler), func(ctx context.Context, id int64, path string) (dispatcher, error) {
			if paths[id] != path {
				t.Error("changed path")
			}
			switch id {
			case a.p.ID:
				if g.calls == 0 {
					return a, nil
				}
				close(waiting)
				<-ctx.Done()
				return dispatcher{}, ctx.Err()
			case b.p.ID:
				select {
				case <-waiting:
				case <-ctx.Done():
				}
				return b, nil
			default:
				if !failed {
					failed = true
					return dispatcher{}, errors.New("bad settings")
				}
				select {
				case <-waiting:
				case <-ctx.Done():
				}
				return c, nil
			}
		})
	}()
	defer func() { cancel(); receive(t, done) }()
	receive(t, waiting)
	active := map[int64]int{}
	for range 4 {
		active[receive(t, starts)]++
	}
	if active[b.p.ID] != 2 || active[c.p.ID] != 2 {
		t.Fatal(active)
	}
	s.mu.Lock()
	count, projects := s.active, len(s.projects)
	s.mu.Unlock()
	if count != 4 || projects != 2 {
		t.Fatalf("active=%d projects=%d", count, projects)
	}
	release <- struct{}{}
	freed := receive(t, stopped)
	if next := receive(t, starts); next != freed {
		t.Fatal("wrong project admitted", next)
	}
	cancel()
	receive(t, done)
	if len(stopped) != 4 || len(starts) != 0 {
		t.Fatal("shutdown did not join active workers or admitted queued work")
	}
}

func TestPromptActivityLifetime(t *testing.T) {
	d, c := acceptanceFixture(t, "main")
	d.activities = new(sync.Map)
	start := d.start
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		server, err := start(ctx, task)
		return &turnGuard{coder: server, d: d, run: task}, err
	}
	var id string
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.after = func(c *offlineCoder) {
		data, err := store.ReadDashboard(t.Context(), d.home, 42)
		if err != nil || len(data.Tasks) != 1 {
			t.Fatal("snapshot", err)
		}
		id = data.Tasks[0].Activity
		if ids := sampleActivity(d.activities, 256).Active; len(ids) != 1 || ids[0] != id || id == "" {
			t.Fatal("missing active prompt")
		}
		cancel()
		if len(sampleActivity(d.activities, 256).Active) != 0 {
			t.Fatal("cancelled prompt still visible during cleanup")
		}
	}
	_, _ = d.poll(ctx, 42)
	if _, ok := d.activities.Load(id); ok || id == "" {
		t.Fatal("prompt lifetime")
	}
}

type activityPeer struct {
	coder
	observe func()
}

func (p activityPeer) Prompt(context.Context, string) (agent.Turn, error) {
	p.observe()
	return agent.Turn{StopReason: "end_turn"}, nil
}

func TestBetweenTurnActivity(t *testing.T) {
	for _, role := range []string{"Coder", "Reviewer"} {
		t.Run(role, func(t *testing.T) {
			var d dispatcher
			var id string
			var sequence []runActivity
			observe := func() {
				a := sampleActivity(d.activities, 256)
				switch {
				case slices.Contains(a.Active, id):
					sequence = append(sequence, prompting)
				case slices.Contains(a.Verifying, id):
					sequence = append(sequence, verifying)
				case slices.Contains(a.Waiting, id):
					sequence = append(sequence, waiting)
				}
			}
			guard := func(run store.Task, peer coder) coder {
				id = run.ActivityID()
				return &turnGuard{coder: activityPeer{peer, observe}, d: d, run: run}
			}
			if role == "Coder" {
				d, _ = acceptanceFixture(t, "main")
				start := d.start
				d.start = func(ctx context.Context, run store.Task) (coder, error) {
					peer, err := start(ctx, run)
					return guard(run, peer), err
				}
			} else {
				var r *offlineTracking
				d, r = reviewFixture(t)
				d.follow = func(_ context.Context, run store.Task, _, path string) (coder, error) {
					peer := &offlineFollowup{offlineTracking: r, run: run, ref: agent.Reference{Agent: run.Agent, Role: agent.Reviewer, Workspace: path, ID: "review-A"}}
					return guard(run, peer), nil
				}
			}
			d.activities = new(sync.Map)
			// Sample at policy rechecks on either side of each prompt.
			d.policy = func(context.Context, map[string][32]byte) bool { observe(); return true }
			if _, err := d.run(t.Context(), 0, Resume{}); err != nil {
				t.Fatal(err)
			}
			want := []runActivity{prompting, verifying, waiting, prompting, verifying}
			if !slices.Equal(slices.Compact(sequence), want) {
				t.Fatal(sequence)
			}
			if _, ok := d.activities.Load(id); ok {
				t.Fatal("activity survived run exit")
			}
		})
	}
}
