package daemon

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
	"github.com/xiefenga/batonic/internal/workspace"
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// Block the first read inside ProcessIdentity.Start's DefaultBranch check.
type identityBarrier chan struct{}

func (b identityBarrier) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet || r.URL.Path != "/app" {
		return nil, errors.New("unexpected identity request")
	}
	close(b)
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func blockIdentity(t *testing.T, d dispatcher, role github.Role, reached chan struct{}) func(context.Context, store.Task, string, string) (coder, error) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	id := github.ProcessIdentity{Binding: github.Binding{Host: "github.com", Role: role, OwnerID: 1, AppID: 2, BotID: 3, InstallationID: 4, RepositoryID: 5}, Repository: "owner/project"}
	tokens, err := github.NewTokenSource(id.Binding, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	if err != nil {
		t.Fatal(err)
	}
	old := http.DefaultTransport
	http.DefaultTransport = identityBarrier(reached)
	t.Cleanup(func() { http.DefaultTransport = old })
	return func(ctx context.Context, task store.Task, purpose, path string) (coder, error) {
		return d.launchRun(ctx, task, id, tokens, purpose, path)
	}
}

func TestControlBeforeLaunch(t *testing.T) {
	for _, stage := range []string{"issue", "identity", "before-fetch", "fetch-start", "after-fetch", "directories", "start"} {
		for _, action := range []string{"pause", "cancel"} {
			t.Run(stage+"/"+action, func(t *testing.T) {
				if stage != "identity" {
					t.Parallel()
				}
				d, c := acceptanceFixture(t, "main")
				ctx := t.Context()
				if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
					t.Fatal(err)
				}
				barrier := prelaunchBarrier{d.source, make(chan struct{})}
				start := d.start
				switch stage {
				case "before-fetch", "fetch-start", "after-fetch":
					d.start = func(ctx context.Context, task store.Task) (coder, error) {
						if stage == "before-fetch" {
							close(barrier.reached)
							<-ctx.Done()
						}
						_, err := d.workspaceEnv(ctx, task, "implement", task.Workspace, nil, func(dir, ref string) error {
							cmd := c.fetchCommand(ctx, dir, task.Target, ref)
							if stage == "fetch-start" {
								close(barrier.reached)
								<-ctx.Done()
								return agent.RunFetch(cmd)
							}
							if err := agent.RunFetch(cmd); err != nil {
								t.Errorf("supervised fetch: %v", err)
								return err
							}
							close(barrier.reached)
							<-ctx.Done()
							return nil
						})
						return nil, err
					}
				case "directories", "start":
					// Stop at each boundary after a supervised fetch, before any ACP process exists.
					d.start = func(ctx context.Context, task store.Task) (coder, error) {
						tree := d.tree(task.Issue)
						path, err := tree.FetchBaseline(ctx, task.BaselineSHA, func(dir, ref string) error {
							return agent.RunFetch(c.fetchCommand(ctx, dir, task.Target, ref))
						})
						if err != nil || path != task.Workspace {
							t.Errorf("prepare baseline before %s: %v", stage, err)
							return nil, errWorkspace
						}
						rev := workspace.Revision{SHA: task.BaselineSHA}
						if stage == "start" {
							if _, err := preparedCoderEnv(ctx, tree, path, rev, nil); err != nil {
								return nil, err
							}
						}
						close(barrier.reached)
						<-ctx.Done()
						if stage == "directories" {
							_, err := preparedCoderEnv(ctx, tree, path, rev, nil)
							return nil, err
						}
						return agent.Start(ctx, agent.Command{Agent: task.Agent, Role: agent.Coder, Dir: path, Path: os.Args[0], Args: []string{"-test.run=^TestControlPeer$"}})
					}
				case "identity":
					launch := blockIdentity(t, d, github.Coder, barrier.reached)
					d.start = func(ctx context.Context, task store.Task) (coder, error) {
						return launch(ctx, task, "implement", task.Workspace)
					}
				default:
					d.source = barrier
				}
				s := newScheduler(1)
				done := make(chan error, 1)
				// A full scan reaches RecheckIssue only after Begin reserves the run.
				go func() { _, err := s.pass(ctx, d, 0, Resume{}); done <- err }()
				select {
				case <-barrier.reached:
				case err := <-done:
					t.Fatalf("scheduler exited before barrier: %v, task %+v", err, recoveryTask(t, d))
				case <-time.After(30 * time.Second):
					t.Fatal("scheduler stalled before launch")
				}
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
				d.start = start
				d.source = c.source
				proof, err := d.db.Recovery(ctx, recoveryTask(t, d))
				if err != nil || proof.Exited {
					t.Fatal(proof, err)
				}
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
					if _, err := d.run(ctx, 0, Resume{}); err != nil || c.starts != 0 || recoveryTask(t, d).RunID != active.RunID {
						t.Fatal("cancelled coding restarted", err)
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
				rejectStartup(t, d, retry)
			})
		}
	}
}

// The child signals receipt of the selected ACP request and leaves it pending.
func TestInitializePeer(t *testing.T) {
	address := os.Getenv("BATONIC_INITIALIZE_PEER")
	if address == "" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	var msg struct {
		ID     int
		Method string
	}
	if !scanner.Scan() || json.Unmarshal(scanner.Bytes(), &msg) != nil || msg.Method != "initialize" {
		os.Exit(1)
	}
	if method := os.Getenv("BATONIC_PENDING_REQUEST"); method != "initialize" {
		fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`+"\n", msg.ID)
		if !scanner.Scan() || json.Unmarshal(scanner.Bytes(), &msg) != nil {
			os.Exit(1)
		}
		if method == "session/prompt" {
			if msg.Method != "session/new" && msg.Method != "session/load" {
				os.Exit(1)
			}
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"sessionId":"%s","modes":{"currentModeId":"native","availableModes":[]}}}`+"\n", msg.ID, os.Getenv("BATONIC_PEER_ID"))
			if !scanner.Scan() || json.Unmarshal(scanner.Bytes(), &msg) != nil {
				os.Exit(1)
			}
		}
		if msg.Method != method {
			os.Exit(1)
		}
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
		// A current platform verdict admits repair without a local review run.
		r.revision.Verdict = "CHANGES_REQUESTED"
	}
	return d, r, launches
}

func TestControlDuringACP(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ phase, method, reason string }{
		{"Coding", "session/prompt", "interrupted"},
		{"RunningReview", "session/prompt", "interrupted"},
		{"Repairing", "session/prompt", "interrupted"},
		{"Coding", "initialize", store.StartupLaunch},
		{"RunningReview", "initialize", store.StartupLaunch},
		{"Repairing", "initialize", store.StartupResumeLaunch},
		{"Coding", "session/new", store.StartupSession},
		{"RunningReview", "session/new", store.StartupSession},
		{"Repairing", "session/load", store.StartupResumeSession},
	} {
		for _, action := range []string{"pause", "cancel"} {
			t.Run(tc.phase+"/"+action+"/"+tc.method, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				var d dispatcher
				if tc.phase == "Coding" {
					var c *offlineCoder
					d, c = acceptanceFixture(t, "main")
					c.after = (*offlineCoder).publish
					if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
						t.Fatal(err)
					}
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
				sessionID := "session-A"
				if tc.phase == "RunningReview" {
					sessionID = "review-A"
				}
				start, follow := d.start, d.follow
				launch := func(ctx context.Context, task store.Task, role agent.Role) (coder, error) {
					return agent.Start(ctx, agent.Command{Agent: task.Agent, Role: role, Path: os.Args[0], Args: []string{"-test.run=^TestInitializePeer$"}, Dir: task.RunWorkspace, Env: []string{"BATONIC_INITIALIZE_PEER=" + listener.Addr().String(), "BATONIC_PENDING_REQUEST=" + tc.method, "BATONIC_PEER_ID=" + sessionID}})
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
					t.Fatal("pending ACP request not received")
				}
				defer func() { _ = conn.Close() }()
				if err = s.control(ctx, d.db, controlKey(t, d, 42, action), nil); err != nil {
					t.Fatal(err)
				}
				if err = receive(t, done); err != nil {
					t.Fatal(err)
				}
				d = reopenPoll(t, d)
				saved := recoveryTask(t, d)
				proof, err := d.db.Recovery(ctx, saved)
				if err != nil || !proof.Exited || saved.Phase != "Blocked" || saved.Reason == terminationUnconfirmed {
					t.Fatal(saved, proof, err)
				}
				if tc.method == "session/prompt" {
					if saved.Turns != 1 || saved.SessionID != sessionID || (saved.RepairRounds == 1) != (tc.phase == "Repairing") || saved.Reason != "interrupted" {
						t.Fatal(saved)
					}
				} else if saved.Turns != 0 || saved.SessionID != "" || saved.RepairRounds != 0 {
					t.Fatal(saved)
				}
				rows, err := store.ReadStatus(ctx, d.home, true, 42)
				if err != nil || len(rows) != 1 || rows[0].Status == "running" || saved.Cancelled != (action == "cancel") || saved.Paused != (action == "pause") {
					t.Fatal(rows, err)
				}
				if action == "cancel" {
					if rows[0].Status != "cancelled" {
						t.Fatal(rows)
					}
					return
				}
				d.start = start
				d.follow = follow
				load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
				if err = newScheduler(1).control(ctx, d.db, controlKey(t, d, 42, "resume"), load); err != nil {
					t.Fatal(err)
				}
				if tc.method == "session/prompt" {
					resumed := recoveryTask(t, d)
					if resumed.Paused || resumed.RunID != saved.RunID || resumed.Reason != "interrupted" || resumed.RepairRounds != saved.RepairRounds {
						t.Fatal(resumed)
					}
					return
				}
				retry := failedStartup(t, d.home, tc.reason)
				retry.Coding, retry.Repair = tc.phase == "Coding", tc.phase == "Repairing"
				out, err := d.run(ctx, 42, retry)
				if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" {
					t.Fatal(out, err)
				}
				rejectStartup(t, d, retry)
			})
		}
	}
}

func TestControlUnconfirmedInitialize(t *testing.T) {
	t.Parallel()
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

func TestControlBeforeFollowupLaunch(t *testing.T) {
	for _, tc := range []struct{ phase, stage string }{{"RunningReview", "issue"}, {"Repairing", "issue"}, {"RunningReview", "identity"}, {"Repairing", "identity"}, {"Repairing", "workspace"}, {"RunningReview", "start"}, {"Repairing", "start"}} {
		phase := tc.phase
		for _, action := range []string{"pause", "cancel"} {
			t.Run(phase+"/"+tc.stage+"/"+action, func(t *testing.T) {
				if tc.stage != "identity" {
					t.Parallel()
				}
				ctx := t.Context()
				d, r, launches := controlledFollowup(t, phase)
				previous := *launches
				barrier := followupBarrier{d.source, d.db, d.p.ID, phase, make(chan struct{})}
				follow := d.follow
				switch tc.stage {
				case "start":
					d.follow = func(ctx context.Context, run store.Task, purpose, path string) (coder, error) {
						if _, err := d.workspaceEnv(ctx, run, purpose, path, nil, nil); err != nil {
							return nil, err
						}
						role := agent.Reviewer
						if purpose == "repair" {
							role = agent.Coder
						}
						close(barrier.reached)
						<-ctx.Done()
						return agent.Start(ctx, agent.Command{Agent: run.Agent, Role: role, Dir: path, Path: os.Args[0], Args: []string{"-test.run=^TestControlPeer$"}})
					}
				case "workspace":
					d.follow = func(ctx context.Context, run store.Task, purpose, path string) (coder, error) {
						close(barrier.reached)
						<-ctx.Done()
						_, err := d.workspaceEnv(ctx, run, purpose, path, nil, nil)
						return nil, err
					}
				case "identity":
					role := github.Reviewer
					if phase == "Repairing" {
						role = github.Coder
					}
					d.follow = blockIdentity(t, d, role, barrier.reached)
				default:
					d.source = barrier
				}
				s := newScheduler(1)
				done := make(chan error, 1)
				go func() { _, err := s.pass(ctx, d, 42, Resume{}); done <- err }()
				receive(t, barrier.reached)
				active := recoveryTask(t, d)
				if err := s.control(ctx, d.db, controlKey(t, d, 42, action), nil); err != nil {
					t.Fatal(err)
				}
				if err := receive(t, done); err != nil {
					t.Fatal(err)
				}
				d = reopenPoll(t, d)
				d.follow = follow
				d.source = barrier.source
				saved := recoveryTask(t, d)
				proof, err := d.db.Recovery(ctx, saved)
				if action == "cancel" {
					if err != nil || proof.Exited || !saved.Cancelled || saved.Reason == terminationUnconfirmed || saved.Turns != 0 || saved.RepairRounds != 0 {
						t.Fatal(saved, proof, err)
					}
					if _, err := d.run(ctx, 0, Resume{}); err != nil || *launches != previous {
						t.Fatal("cancelled work restarted", err)
					}
					return
				}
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
}

func TestResumeVerifiedTarget(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, r, _ := controlledFollowup(t, "RunningReview")
	s := newScheduler(1)
	if err := s.control(ctx, d.db, controlKey(t, d, 42, "pause"), nil); err != nil {
		t.Fatal(err)
	}
	d = reopenPoll(t, d)
	load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
	resume := controlKey(t, d, 42, "resume")
	r.revision.TargetSHA = strings.Repeat("a", 40)
	r.source.ambiguous = true
	if s.control(ctx, d.db, resume, load) == nil {
		t.Fatal("ambiguous PR")
	}
	r.source.ambiguous = false
	if err := s.control(ctx, d.db, resume, load); err != nil {
		t.Fatal(err)
	}
	d = reopenPoll(t, d)
	task := recoveryTask(t, d)
	if tip, err := d.db.GitHubTarget(ctx, task); err != nil || tip != r.revision.TargetSHA || task.BaselineSHA != r.source.baseline {
		t.Fatal(tip, task, err)
	}
	if err := s.control(ctx, d.db, controlKey(t, d, 42, "pause"), nil); err != nil {
		t.Fatal(err)
	}
	r.revision.TargetSHA = r.source.baseline
	if s.control(ctx, d.db, controlKey(t, d, 42, "resume"), load) == nil {
		t.Fatal("target rewind")
	}
}

type savedBarrier struct {
	source
	db      *store.Store
	project int64
	reached chan struct{}
}

func (b savedBarrier) RecheckIssue(ctx context.Context, repo string, number int64, labels []string) (platform.Issue, error) {
	task, err := b.db.Task(ctx, b.project, number)
	if err == nil && task.SessionID != "" && task.Turns == 0 {
		close(b.reached)
		<-ctx.Done()
		return platform.Issue{}, ctx.Err()
	}
	return b.source.RecheckIssue(ctx, repo, number, labels)
}

type restoredFirst struct {
	coder
	expected agent.Reference
}

func (p restoredFirst) Open(_ context.Context, prior *agent.Reference, _ func(context.Context, agent.Reference) error) (agent.Reference, error) {
	if prior == nil || !sameSession(*prior, p.expected) {
		return agent.Reference{}, agent.ErrOptions
	}
	return *prior, nil
}

func TestResumeBeforeFirstPrompt(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"Coding", "RunningReview", "Repairing"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			var d dispatcher
			var src *offlineSource
			if phase == "Coding" {
				var c *offlineCoder
				d, c = acceptanceFixture(t, "main")
				c.after = (*offlineCoder).publish
				src = c.source
				if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
					t.Fatal(err)
				}
			} else {
				var r *offlineTracking
				d, r, _ = controlledFollowup(t, phase)
				src = r.source
			}
			barrier := savedBarrier{d.source, d.db, d.p.ID, make(chan struct{})}
			d.source = barrier
			s := newScheduler(1)
			done := make(chan error, 1)
			go func() { _, err := s.pass(ctx, d, 42, Resume{}); done <- err }()
			receive(t, barrier.reached)
			active := recoveryTask(t, d)
			if active.Phase != phase || active.SessionID == "" || active.Turns != 0 {
				t.Fatal(active)
			}
			if err := s.control(ctx, d.db, controlKey(t, d, 42, "pause"), nil); err != nil {
				t.Fatal(err)
			}
			if err := receive(t, done); err != nil {
				t.Fatal(err)
			}
			d.source = barrier.source
			d = reopenPoll(t, d)
			load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
			if err := newScheduler(1).control(ctx, d.db, controlKey(t, d, 42, "resume"), load); err != nil {
				t.Fatal(err, recoveryTask(t, d))
			}
			rows, err := store.ReadStatus(ctx, d.home, true, 42)
			if err != nil || len(rows) != 1 || !rows[0].ResumeSession || rows[0].RetryRepair || rows[0].RepairRounds != 0 {
				t.Fatal(rows, err)
			}
			request := Resume{Session: true, Run: active.RunID, Version: rows[0].Version, SHA: rows[0].Revision}
			src.revoked = true
			rejectStartup(t, d, request)
			src.revoked = false
			wrong := request
			wrong.SHA = strings.Repeat("9", 40)
			rejectStartup(t, d, wrong)
			if phase == "Coding" {
				waiting := d
				waiting.source = &dependencySource{offlineSource: src, links: map[int64][]int64{42: {41}}}
				out, err := waiting.run(ctx, 42, request)
				if err != nil || len(out) != 1 || out[0].Phase != "Waiting" || out[0].Reason != "awaiting merge #41" {
					t.Fatal(out, err)
				}
				start := d.start
				d.start = func(ctx context.Context, run store.Task) (coder, error) {
					peer, err := start(ctx, run)
					return restoredFirst{peer, *savedReference(active, agent.Coder)}, err
				}
			} else {
				follow := d.follow
				d.follow = func(ctx context.Context, run store.Task, purpose, path string) (coder, error) {
					peer, err := follow(ctx, run, purpose, path)
					role := agent.Reviewer
					if phase == "Repairing" {
						role = agent.Coder
					}
					return restoredFirst{peer, *savedReference(active, role)}, err
				}
			}
			out, err := d.run(ctx, 42, request)
			next := recoveryTask(t, d)
			if err != nil || len(out) != 1 || next.Phase != "Reviewing" || next.Turns != 1 || next.SessionID != active.SessionID || next.RunID == active.RunID || (next.RepairRounds == 1) != (phase == "Repairing") {
				t.Fatal(out, next, err)
			}
			rejectStartup(t, d, request)
		})
	}
}

// Return the correct restored reference only after the control has committed.
type restoredBarrier struct {
	coder
	reached chan struct{}
}

func (p restoredBarrier) Open(ctx context.Context, prior *agent.Reference, save func(context.Context, agent.Reference) error) (agent.Reference, error) {
	ref, err := p.coder.Open(ctx, prior, save)
	close(p.reached)
	<-ctx.Done()
	return ref, err
}

func TestControlBeforeRestoredSave(t *testing.T) {
	t.Parallel()
	for _, purpose := range []string{"review", "repair"} {
		for _, action := range []string{"pause", "cancel"} {
			t.Run(purpose+"/"+action, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				d, r, _ := controlledFollowup(t, "RunningReview")
				if purpose == "review" {
					// Restore a real reviewer session after the first repair.
					reviewPass(t, d, "Reviewing")
					reviewPass(t, d, "Reviewing")
				} else {
					r.revision.Verdict = "CHANGES_REQUESTED"
				}
				rounds := recoveryTask(t, d).RepairRounds
				follow := d.follow
				launch := func(ctx context.Context, run store.Task, kind, path string) (coder, error) {
					peer, err := follow(ctx, run, kind, path)
					peer.(*offlineFollowup).restore = true
					return peer, err
				}
				reached := make(chan struct{})
				d.follow = func(ctx context.Context, run store.Task, kind, path string) (coder, error) {
					peer, err := launch(ctx, run, kind, path)
					return restoredBarrier{peer, reached}, err
				}
				s := newScheduler(1)
				done := make(chan error, 1)
				go func() { _, err := s.pass(ctx, d, 42, Resume{}); done <- err }()
				receive(t, reached)
				if err := s.control(ctx, d.db, controlKey(t, d, 42, action), nil); err != nil {
					t.Fatal(err)
				}
				if err := receive(t, done); err != nil {
					t.Fatal(err)
				}
				d = reopenPoll(t, d)
				d.follow = launch
				saved := recoveryTask(t, d)
				proof, err := d.db.Recovery(ctx, saved)
				if err != nil || !proof.Exited || saved.Reason != store.StartupResumeSession || saved.Turns != 0 || saved.SessionID != "" || saved.RepairRounds != rounds || saved.Cancelled != (action == "cancel") || saved.Paused != (action == "pause") {
					t.Fatal(saved, proof, err)
				}
				if action == "pause" {
					resumeStartupOnce(t, d, store.StartupResumeSession, false, purpose == "repair")
				}
			})
		}
	}
}

func resumeStartupOnce(t *testing.T, d dispatcher, reason string, coding, repair bool) {
	t.Helper()
	ctx := t.Context()
	load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
	if err := newScheduler(1).control(ctx, d.db, controlKey(t, d, 42, "resume"), load); err != nil {
		t.Fatal(err)
	}
	retry := failedStartup(t, d.home, reason)
	retry.Coding, retry.Repair = coding, repair
	out, err := d.run(ctx, 42, retry)
	if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || recoveryTask(t, d).Turns != 1 {
		t.Fatal(out, err)
	}
	rejectStartup(t, d, retry)
}

func TestRestartControlledStartup(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, stage string }{
		{"initialize", store.StartupLaunch}, {"session-new", store.StartupSession}, {"review-new", store.StartupSession}, {"repair-load", store.StartupResumeSession},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			coding, repair := tc.name == "initialize" || tc.name == "session-new", tc.name == "repair-load"
			var d dispatcher
			var active store.Task
			var err error
			if coding {
				var c *offlineCoder
				d, c = acceptanceFixture(t, "main")
				c.after = (*offlineCoder).publish
				if err = d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
					t.Fatal(err)
				}
				claim, _, e := d.claimTask(ctx, 42, 0)
				if e != nil {
					t.Fatal(e)
				}
				path, e := d.tree(42).CodingPath(ctx, c.source.baseline)
				if e != nil {
					t.Fatal(e)
				}
				active, err = d.db.Begin(ctx, claim, d.cfg.Coding.Agent, path, c.source.baseline, "main")
				if err == nil {
					_, err = d.start(ctx, active)
				}
			} else {
				d, _, _ = controlledFollowup(t, "RunningReview")
				action := workflow.Review
				if repair {
					reviewPass(t, d, "Reviewing")
					action = workflow.Repair
				}
				task := recoveryTask(t, d)
				f, why := d.plan(ctx, task, action, repair)
				if why != "" || !f.prepare(ctx, task) {
					t.Fatal(why)
				}
				active, err = d.db.BeginRun(ctx, task, f.purpose, f.name, f.path)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = d.db.SetControls(ctx, active, true, false); err != nil {
				t.Fatal(err)
			}
			// Simulate a crash at the durable boundary, before FinishStopped.
			if err = d.confirmExit(ctx, active, tc.stage); err != nil {
				t.Fatal(err)
			}
			if err = d.db.Close(); err != nil {
				t.Fatal(err)
			}
			d = reopenPoll(t, d)
			saved := recoveryTask(t, d)
			if saved.Reason != tc.stage || !saved.Paused || saved.Turns != 0 || saved.SessionID != "" || saved.RepairRounds != 0 {
				t.Fatal(saved)
			}
			resumeStartupOnce(t, d, tc.stage, coding, repair)
		})
	}
}
