package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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

// The child signals receipt of initialize, then waits without replying.
func TestInitializePeer(t *testing.T) {
	address := os.Getenv("BATONIC_INITIALIZE_PEER")
	if address == "" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	var msg struct{ Method string }
	if !scanner.Scan() || json.Unmarshal(scanner.Bytes(), &msg) != nil || msg.Method != "initialize" {
		os.Exit(1)
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", address)
	if err != nil {
		os.Exit(1)
	}
	_, _ = io.Copy(io.Discard, conn)
	os.Exit(0)
}

func controlledFollowup(t *testing.T, phase string) (dispatcher, *offlineTracking, *int) {
	t.Helper()
	ctx := t.Context()
	d, r := reviewFixture(t)
	if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	launches := new(int)
	d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
		(*launches)++
		p := &offlineFollowup{offlineTracking: r, run: run, ref: agent.Reference{Role: agent.Reviewer, Agent: run.Agent, Workspace: path, ID: "review"}}
		if purpose == "repair" {
			p.ref = agent.Reference{Role: agent.Coder, Agent: r.task.Agent, Workspace: r.task.Workspace, ID: "session-A", Options: map[string]string{"mode": "native"}}
			p.restore = true
			p.onRepair = p.publishRepair
		}
		return p, nil
	}
	if phase == "Repairing" {
		reviewPass(t, d, "Reviewing")
	}
	return d, r, launches
}

func TestControlDuringInitialize(t *testing.T) {
	for _, tc := range []struct{ phase, action string }{
		{"Coding", "pause"}, {"Coding", "cancel"}, {"RunningReview", "pause"}, {"Repairing", "pause"},
	} {
		t.Run(tc.phase+"/"+tc.action, func(t *testing.T) {
			ctx := t.Context()
			var d dispatcher
			if tc.phase == "Coding" {
				d, _ = acceptanceFixture(t, "main")
			} else {
				d, _, _ = controlledFollowup(t, tc.phase)
			}
			var config net.ListenConfig
			listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			connected := make(chan net.Conn, 1)
			go func() { conn, _ := listener.Accept(); connected <- conn }()
			start, follow := d.start, d.follow
			launch := func(ctx context.Context, task store.Task, role agent.Role) (coder, error) {
				return agent.Start(ctx, agent.Command{Agent: task.Agent, Role: role, Path: os.Args[0], Args: []string{"-test.run=^TestInitializePeer$"}, Dir: task.RunWorkspace, Env: []string{"BATONIC_INITIALIZE_PEER=" + listener.Addr().String()}})
			}
			d.start = func(ctx context.Context, task store.Task) (coder, error) {
				if _, err := start(ctx, task); err != nil {
					return nil, err
				}
				return launch(ctx, task, agent.Coder)
			}
			d.follow = func(ctx context.Context, task store.Task, purpose, _ string) (coder, error) {
				if purpose == "review" {
					return launch(ctx, task, agent.Reviewer)
				}
				return launch(ctx, task, agent.Coder)
			}
			s := newScheduler(1)
			done := make(chan error, 1)
			go func() { _, err := s.pass(ctx, d, 42, Resume{}); done <- err }()
			conn := receive(t, connected)
			if conn == nil {
				t.Fatal("initialize not received")
			}
			defer func() { _ = conn.Close() }()
			if err = s.control(ctx, d.db, controlKey(t, d, 42, tc.action), nil); err != nil {
				t.Fatal(err)
			}
			if err = receive(t, done); err != nil {
				t.Fatal(err)
			}
			d = reopenPoll(t, d)
			saved := recoveryTask(t, d)
			proof, err := d.db.Recovery(ctx, saved)
			if err != nil || !proof.Exited || saved.Phase != "Blocked" || saved.Reason == terminationUnconfirmed || saved.Turns != 0 || saved.SessionID != "" || saved.RepairRounds != 0 {
				t.Fatal(saved, proof, err)
			}
			rows, err := store.ReadStatus(ctx, d.home, true, 42)
			if err != nil || len(rows) != 1 || rows[0].Status == "running" || saved.Cancelled != (tc.action == "cancel") || saved.Paused != (tc.action == "pause") {
				t.Fatal(rows, err)
			}
			if tc.action == "cancel" {
				if rows[0].Status != "cancelled" {
					t.Fatal(rows)
				}
				return
			}
			if tc.phase == "Coding" {
				failedStartup(t, d.home, store.StartupLaunch)
				return
			}
			d.follow = follow
			load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
			if err = newScheduler(1).control(ctx, d.db, controlKey(t, d, 42, "resume"), load); err != nil {
				t.Fatal(err)
			}
			reason := store.StartupLaunch
			if tc.phase == "Repairing" {
				reason = store.StartupResumeLaunch
			}
			retry := failedStartup(t, d.home, reason)
			retry.Coding, retry.Repair = false, tc.phase == "Repairing"
			out, err := d.run(ctx, 42, retry)
			if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" {
				t.Fatal(out, err)
			}
		})
	}
}

func TestControlUnconfirmedInitialize(t *testing.T) {
	ctx := t.Context()
	d, _ := acceptanceFixture(t, "main")
	reached := make(chan struct{})
	d.start = func(ctx context.Context, _ store.Task) (coder, error) {
		close(reached)
		<-ctx.Done()
		return nil, agent.ErrTerminationUnconfirmed
	}
	s := newScheduler(1)
	done := make(chan error, 1)
	go func() { _, err := s.pass(ctx, d, 42, Resume{}); done <- err }()
	receive(t, reached)
	if err := s.control(ctx, d.db, controlKey(t, d, 42, "pause"), nil); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, done); !errors.Is(err, agent.ErrTerminationUnconfirmed) {
		t.Fatal(err)
	}
	d = reopenPoll(t, d)
	saved := recoveryTask(t, d)
	proof, err := d.db.Recovery(ctx, saved)
	if err != nil || proof.Exited || !saved.Paused || saved.Phase != "Coding" || saved.Reason != terminationUnconfirmed || s.quarantined != 1 {
		t.Fatal(saved, proof, err)
	}
}

type followupBarrier struct {
	source
	db      *store.Store
	project int64
	phase   string
	reached chan struct{}
}

func (b followupBarrier) RecheckIssue(ctx context.Context, repo string, number int64, labels []string) (platform.Issue, error) {
	task, err := b.db.Task(ctx, b.project, number)
	if err != nil {
		return platform.Issue{}, err
	}
	if task.Phase == b.phase {
		close(b.reached)
		<-ctx.Done()
		return platform.Issue{}, ctx.Err()
	}
	return b.source.RecheckIssue(ctx, repo, number, labels)
}

func TestPauseBeforeFollowupLaunch(t *testing.T) {
	for _, phase := range []string{"RunningReview", "Repairing"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			d, r, launches := controlledFollowup(t, phase)
			previous := *launches
			barrier := followupBarrier{d.source, d.db, d.p.ID, phase, make(chan struct{})}
			d.source = barrier
			s := newScheduler(1)
			done := make(chan error, 1)
			go func() { _, err := s.pass(ctx, d, 42, Resume{}); done <- err }()
			receive(t, barrier.reached)
			active := recoveryTask(t, d)
			if err := s.control(ctx, d.db, controlKey(t, d, 42, "pause"), nil); err != nil {
				t.Fatal(err)
			}
			if err := receive(t, done); err != nil {
				t.Fatal(err)
			}
			d = reopenPoll(t, d)
			d.source = barrier.source
			saved := recoveryTask(t, d)
			proof, err := d.db.Recovery(ctx, saved)
			expectedPurpose := "unstarted_review"
			if phase == "Repairing" {
				expectedPurpose = "unstarted_repair"
			}
			if proof.Purpose != expectedPurpose || saved.Phase != "Reviewing" {
				t.Fatal(saved, proof)
			}
			if err != nil || proof.Exited || saved.RunID != active.RunID || !saved.Paused || saved.Turns != 0 || saved.RepairRounds != 0 || *launches != previous {
				t.Fatal(saved, proof, err)
			}
			key := controlKey(t, d, 42, "resume")
			load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
			s = newScheduler(1)
			base := r.revision.BaseSHA
			r.revision.BaseSHA = r.revision.HeadSHA
			if s.control(ctx, d.db, key, load) == nil {
				t.Fatal("resumed after base change")
			}
			r.revision.BaseSHA = base
			if err := s.control(ctx, d.db, key, load); err != nil {
				t.Fatal(err)
			}
			if *launches != previous || recoveryTask(t, d).RepairRounds != 0 {
				t.Fatal("resume dispatched work")
			}
			reviewPass(t, d, "Reviewing")
			next := recoveryTask(t, d)
			if next.RunID <= saved.RunID || *launches != previous+1 || next.Turns != 1 || (next.RepairRounds == 1) != (phase == "Repairing") {
				t.Fatal(next)
			}
		})
	}
}
