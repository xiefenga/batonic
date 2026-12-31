package daemon

import (
	"context"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

type scheduledMerger struct {
	*recoveryMerger
	result platform.MergeReceipt
}

func (m *scheduledMerger) QueueResult(_ context.Context, n int64, id string) (platform.MergeReceipt, error) {
	if n != m.want.PullRequest.Number || id != "original" {
		m.t.Fatal("unexpected queue lookup", n, id)
	}
	return m.result, nil
}

func TestMergeTargetRestart(t *testing.T) {
	for _, mode := range []string{"direct", "lost native receipt", "queue removal"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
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
			queue := mode != "direct"
			reserved, err := d.db.ReserveMerge(ctx, task, id, queue)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "queue removal" {
				intent, err := d.db.MergeIntent(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				if err = d.db.ObserveMerge(ctx, intent, platform.MergeReceipt{ID: "original", Queued: true}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = d.db.SetControls(ctx, reserved, true, false); err != nil {
				t.Fatal(err)
			}
			if err = d.db.Close(); err != nil {
				t.Fatal(err)
			}
			db := openOfflineStore(t, d.home)
			writer := &scheduledMerger{recoveryMerger: &recoveryMerger{t: t, want: platform.MergeWrite{Method: "squash", Identity: id, Queue: queue, PullRequest: platform.PullRequest{Number: task.PullRequest, HeadSHA: task.HeadSHA, Target: task.Target, Branch: task.Branch}}}}
			service := MergeService{Store: db, Identity: id, Writer: writer}
			s := newScheduler(1)
			check := func(target string, want bool) {
				t.Helper()
				called := false
				err := s.withMergeTarget(ctx, d.p, target, service, func(context.Context) error {
					if _, ok := s.tryMergeTarget(d.p, target); ok {
						t.Fatal("target released before dispatch")
					}
					called = true
					return nil
				})
				if err != nil || called != want {
					t.Fatalf("target %s: dispatched=%v err=%v", target, called, err)
				}
			}
			check(task.Target, false)
			check("unrelated", true)
			if mode == "queue removal" {
				writer.result = platform.MergeReceipt{ID: "original", Queued: true}
				check(task.Target, false)
				writer.result = platform.MergeReceipt{ID: "different", Rejected: true}
				check(task.Target, false)
				writer.result = platform.MergeReceipt{ID: "original", Rejected: true}
			} else {
				writer.merged = true
			}
			check(task.Target, true)
			rows, err := db.UnresolvedMerges(ctx, d.p.ID, task.Target)
			if err != nil || len(rows) != 0 {
				t.Fatal(rows, err)
			}
			current, err := db.Task(ctx, d.p.ID, task.Issue)
			if err != nil || !current.Paused || current.Phase == "Done" {
				t.Fatal(current, err)
			}
		})
	}
}
