package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

func controlKey(t *testing.T, d dispatcher, issue int64, action string) ipc.Control {
	t.Helper()
	task, err := d.db.Task(t.Context(), d.p.ID, issue)
	if err != nil {
		t.Fatal(err)
	}
	return ipc.Control{Action: action, Project: d.p.ID, Issue: issue, Task: task.ID, Version: task.Version}
}

func TestWaitingControls(t *testing.T) {
	d, r := reviewFixture(t)
	ctx := t.Context()
	s := newScheduler(1)
	load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
	pause := controlKey(t, d, 42, "pause")
	wrong := pause
	wrong.Task++
	if s.control(ctx, d.db, wrong, load) == nil || s.control(ctx, d.db, pause, load) != nil || s.control(ctx, d.db, pause, load) == nil {
		t.Fatal("snapshot check")
	}
	resume := controlKey(t, d, 42, "resume")
	if s.control(ctx, d.db, resume, load) == nil {
		t.Fatal("disabled project resumed")
	}
	if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	r.source.revoked = true
	if s.control(ctx, d.db, resume, load) == nil {
		t.Fatal("lost authorization")
	}
	r.source.revoked = false
	base := r.revision.BaseSHA
	r.revision.BaseSHA = r.revision.HeadSHA
	if s.control(ctx, d.db, resume, load) == nil {
		t.Fatal("changed base")
	}
	r.revision.BaseSHA = base
	if err := s.control(ctx, d.db, resume, load); err != nil {
		t.Fatal(err)
	}
	r.revision.Merged = true
	reviewPass(t, d, "Done")
	if s.control(ctx, d.db, controlKey(t, d, 42, "cancel"), load) == nil {
		t.Fatal("cancelled completed task")
	}
}

// A separate ACP executable stays alive until its supervisor shuts down.
func TestControlPeer(t *testing.T) {
	if os.Getenv("BATONIC_CONTROL_PEER") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	var msg struct{ ID int }
	if !scanner.Scan() || json.Unmarshal(scanner.Bytes(), &msg) != nil {
		os.Exit(1)
	}
	fmt.Printf("{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"protocolVersion\":1,\"agentCapabilities\":{\"loadSession\":true}}}\n", msg.ID)
	for scanner.Scan() {
	}
	os.Exit(0)
}

func TestControlRunningAndQueued(t *testing.T) {
	for _, action := range []string{"pause", "cancel"} {
		t.Run(action, func(t *testing.T) {
			d, _ := acceptanceFixture(t, "main")
			ctx := t.Context()
			started := make(chan *agent.Server, 1)
			start := d.start
			d.start = func(ctx context.Context, task store.Task) (coder, error) {
				if _, err := start(ctx, task); err != nil {
					return nil, err
				}
				server, err := agent.Start(ctx, agent.Command{Agent: task.Agent, Role: agent.Coder, Path: os.Args[0], Args: []string{"-test.run=^TestControlPeer$"}, Dir: task.Workspace, Env: []string{"BATONIC_CONTROL_PEER=1"}})
				if err == nil {
					started <- server
				}
				return server, err
			}
			s := newScheduler(1)
			done := make(chan error, 1)
			go func() { _, err := s.pass(ctx, d, 42, Resume{}); done <- err }()
			server := receive(t, started)
			task, err := d.db.Task(ctx, d.p.ID, 42)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(task.Workspace, "keep")
			if err := os.WriteFile(file, []byte("edit"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, _, err = d.db.Claim(ctx, d.p.ID, 43); err != nil {
				t.Fatal(err)
			}
			pending := s.submit(ctx, d, []candidate{queuedIssue(43)})
			if err = s.control(ctx, d.db, controlKey(t, d, 43, "cancel"), nil); err != nil {
				t.Fatal(err)
			}
			receive(t, pending[0].done)
			if err = s.control(ctx, d.db, controlKey(t, d, 42, action), nil); err != nil {
				t.Fatal(err)
			}
			if err = receive(t, done); err != nil {
				t.Fatal(err)
			}
			receive(t, server.Done())
			saved, err := d.db.Task(ctx, d.p.ID, 42)
			proof, e := d.db.Recovery(ctx, saved)
			if err != nil || e != nil || !proof.Exited || saved.Phase != "Blocked" || saved.Cancelled != (action == "cancel") || saved.Paused != (action == "pause") {
				t.Fatal(saved, proof, err, e)
			}
			if b, err := os.ReadFile(file); err != nil || string(b) != "edit" {
				t.Fatal("lost edit")
			}
			if _, err = s.pass(ctx, d, 42, Resume{}); err != nil {
				t.Fatal(err)
			}
			if controlKey(t, d, 42, action).Version != saved.Version {
				t.Fatal("relaunched")
			}
		})
	}
}

func TestConcurrentControls(t *testing.T) {
	d, _ := acceptanceFixture(t, "main")
	ctx := t.Context()
	s := newScheduler(1)
	if _, _, err := d.db.Claim(ctx, d.p.ID, 42); err != nil {
		t.Fatal(err)
	}
	if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
	pause := controlKey(t, d, 42, "pause")
	if err := s.control(ctx, d.db, pause, load); err != nil {
		t.Fatal(err)
	}
	resume := controlKey(t, d, 42, "resume")
	if err := s.control(ctx, d.db, resume, load); err != nil {
		t.Fatal(err)
	}
	pause = controlKey(t, d, 42, "pause")
	cancel := pause
	cancel.Action = "cancel"
	results := make(chan error, 2)
	for _, c := range []ipc.Control{pause, cancel} {
		go func() { results <- s.control(ctx, d.db, c, load) }()
	}
	first, second := receive(t, results), receive(t, results)
	if (first == nil) == (second == nil) {
		t.Fatal("expected one winner")
	}
}

func TestControlsPreserveBlocks(t *testing.T) {
	for _, reason := range []string{"permission", terminationUnconfirmed, "uncertain"} {
		t.Run(reason, func(t *testing.T) {
			d, _ := reviewFixture(t)
			ctx := t.Context()
			s := newScheduler(1)
			task, err := d.db.Task(ctx, d.p.ID, 42)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = d.db.Transition(ctx, task, "Blocked", reason, ""); err != nil {
				t.Fatal(err)
			}
			if err = d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
				t.Fatal(err)
			}
			if err = s.control(ctx, d.db, controlKey(t, d, 42, "pause"), nil); err != nil {
				t.Fatal(err)
			}
			if s.control(ctx, d.db, controlKey(t, d, 42, "resume"), func(context.Context, int64, string) (dispatcher, error) { return d, nil }) == nil {
				t.Fatal("overrode block")
			}
			saved, err := d.db.Task(ctx, d.p.ID, 42)
			if err != nil || !saved.Paused || saved.Reason != reason {
				t.Fatal(saved, err)
			}
		})
	}
}

type prelaunchBarrier struct {
	source
	reached chan struct{}
}

func (b prelaunchBarrier) RecheckIssue(ctx context.Context, _ string, _ int64, _ []string) (platform.Issue, error) {
	close(b.reached)
	<-ctx.Done()
	return platform.Issue{}, ctx.Err()
}

func TestControlBeforeLaunch(t *testing.T) {
	for _, action := range []string{"pause", "cancel"} {
		t.Run(action, func(t *testing.T) {
			d, c := acceptanceFixture(t, "main")
			ctx := t.Context()
			if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
				t.Fatal(err)
			}
			barrier := prelaunchBarrier{d.source, make(chan struct{})}
			d.source = barrier
			s := newScheduler(1)
			done := make(chan error, 1)
			// A full scan reaches RecheckIssue only after Begin reserves the run.
			go func() { _, err := s.pass(ctx, d, 0, Resume{}); done <- err }()
			receive(t, barrier.reached)
			active := recoveryTask(t, d)
			if active.Phase != "Coding" || active.RunID == 0 {
				t.Fatal(active)
			}
			if err := s.control(ctx, d.db, controlKey(t, d, 42, action), nil); err != nil {
				t.Fatal(err)
			}
			if err := receive(t, done); err != nil {
				t.Fatal(err)
			}
			d = reopenPoll(t, d)
			d.source = c.source
			saved := recoveryTask(t, d)
			rows, err := store.ReadStatus(ctx, d.home, true, 42)
			if err != nil || len(rows) != 1 || rows[0].Status == "running" || saved.RunID != active.RunID || saved.Phase != "Blocked" || saved.Reason == terminationUnconfirmed || saved.Cancelled != (action == "cancel") || saved.Paused != (action == "pause") || c.starts != 0 {
				t.Fatal(saved, rows, err)
			}
			load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
			err = newScheduler(1).control(ctx, d.db, controlKey(t, d, 42, "resume"), load)
			if action == "cancel" {
				if err == nil || rows[0].Status != "cancelled" {
					t.Fatal("cancellation lost")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			retry := failedStartup(t, d.home, store.StartupLaunch)
			c.after = (*offlineCoder).publish
			out, err := d.run(ctx, 42, retry)
			if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || c.starts != 1 {
				t.Fatal(out, err)
			}
		})
	}
}
