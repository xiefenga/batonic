package daemon

import (
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xiefenga/batonic/internal/config"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

type controlMerger struct{ writes atomic.Int32 }

func (*controlMerger) VerifyMethod(context.Context, platform.MergeWrite) error { return nil }
func (w *controlMerger) Submit(context.Context, platform.MergeWrite) (platform.MergeReceipt, error) {
	w.writes.Add(1)
	return platform.MergeReceipt{ID: "123", Queued: true}, nil
}

func TestMergeControl(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d, _ := reviewFixture(t)
	task, err := d.db.Task(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	task, err = d.db.Transition(ctx, task, "AwaitingMerge", "", "")
	if err != nil {
		t.Fatal(err)
	}
	id := platform.MergeIdentity{Host: d.p.Host, Repository: d.p.Repository, RepositoryID: d.p.RepositoryID, OwnerID: 2, CoderID: d.p.CoderID, ReviewerID: d.p.ReviewerID, MergerID: 88}
	e := workflow.MergeEvidence{Identity: id, Change: platform.PullRequest{Number: task.PullRequest, HeadSHA: task.HeadSHA, Target: task.Target, Branch: task.Branch}, AuthorID: id.CoderID, ApproverID: id.ReviewerID, ApprovedHead: task.HeadSHA, ChecksHead: task.HeadSHA, Authorized: true, Managed: true, OpenNonDraft: true, WriterIdle: true, RequiredChecksSatisfied: true, DiscussionsClear: true, ConflictFree: true, RequirementsVerified: true, QueuePolicyKnown: true, ConditionalQueue: true}
	writer := new(controlMerger)
	s := newScheduler(1)
	var revoke atomic.Bool
	c := mergeControls{d.db, d.home, s, func(_ context.Context, _ *store.Store, _ string, _ int64, authorize MergeAuthorization) (MergeService, error) {
		return MergeService{Store: d.db, Identity: id, Writer: writer, Observe: func(ctx context.Context, current store.Task) (workflow.MergeEvidence, error) {
			if revoke.Swap(false) {
				if err := os.WriteFile(filepath.Join(d.home, "config.yaml"), []byte("merge: {mode: manual}"), 0600); err != nil {
					return workflow.MergeEvidence{}, err
				}
			}
			live := e
			live.Method, live.Authorized = authorize(ctx, current)
			return live, nil
		}}, nil
	}}
	endpoint := ipc.Isolated(rand.Uint64())
	server, err := endpoint.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server.SetMerge(d.home, c.preview)
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, cancel, d.db, 1) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	m := ipc.MergeTarget{Project: d.p.ID, Issue: task.Issue, Task: task.ID, Version: task.Version, Change: task.PullRequest, Host: d.p.Host, Repository: d.p.Repository, Target: task.Target, Head: task.HeadSHA, Unique: true}
	call := func(ticket, state string) string {
		t.Helper()
		r, err := endpoint.Merge(ctx, d.home, m, ticket)
		if err != nil || r.State != state {
			t.Fatalf("want %s, got %s %s %v", state, r.State, r.Reason, err)
		}
		if state == "ready" && (!r.Queue || r.Method != "squash" || r.Checks == "") {
			t.Fatal("bad preview")
		}
		return r.Ticket
	}
	mode := func(value string) {
		if err := os.WriteFile(filepath.Join(d.home, "config.yaml"), []byte("merge: {mode: "+value+"}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	call("", "refused")
	mode("confirm")
	cfg, err := config.Load(d.home, d.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.settings = map[int64]projectSettings{d.p.ID: {cfg: cfg}}
	s.mu.Unlock()
	live := c
	live.prepare = NewMergeService
	refusal, submit := live.preview(ctx, m)
	if refusal.State != "refused" || !strings.Contains(refusal.Reason, "Merger") || submit != nil {
		t.Fatal("missing registration did not block preview", refusal)
	}
	ticket := call("", "ready")
	mode("manual")
	call(ticket, "refused")
	mode("confirm")
	call(ticket, "refused")
	m.Version++
	call("", "refused")
	m.Version--
	ticket = call("", "ready")
	revoke.Store(true)
	call(ticket, "refused")
	call(ticket, "refused")
	mode("confirm")
	m.Version++
	ticket = call("", "ready")
	call(ticket, "queued")
	call(ticket, "refused")
	if writer.writes.Load() != 1 {
		t.Fatal("incorrect dispatch count")
	}
}
