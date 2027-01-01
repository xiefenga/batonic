package daemon

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

type testMergeWriter func(context.Context, platform.MergeWrite) error

func (testMergeWriter) VerifyMethod(context.Context, platform.MergeWrite) error { return nil }
func (*recoveryMerger) VerifyMethod(context.Context, platform.MergeWrite) error { return nil }

func (f testMergeWriter) Submit(ctx context.Context, w platform.MergeWrite) (platform.MergeReceipt, error) {
	return platform.MergeReceipt{}, f(ctx, w)
}

func TestMergeRefusalReason(t *testing.T) {
	const message = "verify live policy"
	refusal := mergeRefusal(message)
	for _, err := range []error{nil, store.ErrStale, errors.New(message), errors.New("private store detail"), ErrMergeUncertain, errors.Join(ErrMergeUncertain, refusal)} {
		if reason, ok := MergeRefusalReason(err); ok || reason != "" {
			t.Fatal("unsafe classification", reason)
		}
	}
	if reason, ok := MergeRefusalReason(fmt.Errorf("private context: %w", refusal)); !ok || reason != message {
		t.Fatal(reason)
	}
}

type deniedMerger struct{ MergeWriter }

func (deniedMerger) VerifyMethod(context.Context, platform.MergeWrite) error {
	return errors.New("private permission detail")
}

type rejectedWriter struct{ testMergeWriter }

func (w rejectedWriter) Submit(ctx context.Context, op platform.MergeWrite) (platform.MergeReceipt, error) {
	return platform.MergeReceipt{Rejected: true}, w.testMergeWriter(ctx, op)
}

type receiptWriter struct {
	testMergeWriter
	beforeReturn func()
}

func (w receiptWriter) Submit(context.Context, platform.MergeWrite) (platform.MergeReceipt, error) {
	w.beforeReturn()
	return platform.MergeReceipt{ID: "entry", Queued: true}, nil
}

func TestConditionalMerge(t *testing.T) {
	for _, scenario := range []string{"cancel refresh", "direct rejection", "rotation", "cancel rejection", "cancel receipt", "stale receipt", "permission lost", "observation failed", "changed method", "changed head", "stale review", "revoked", "writer", "unknown checks", "mandatory queue unavailable", "paused", "timeout after success"} {
		t.Run(scenario, func(t *testing.T) {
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
			e := workflow.MergeEvidence{Identity: id, Change: platform.PullRequest{Number: task.PullRequest, HeadSHA: task.HeadSHA, Target: task.Target, Branch: task.Branch}, AuthorID: id.CoderID, ApproverID: id.ReviewerID, ApprovedHead: task.HeadSHA, ChecksHead: task.HeadSHA, Authorized: true, Managed: true, OpenNonDraft: true, WriterIdle: true, RequiredChecksSatisfied: true, DiscussionsClear: true, ConflictFree: true, RequirementsVerified: true, QueuePolicyKnown: true, ConditionalQueue: true, ConditionalDirect: true}
			writes := 0
			s := MergeService{Store: d.db, Identity: id, Observe: func(ctx context.Context, current store.Task) (workflow.MergeEvidence, error) {
				if current.Version != task.Version && scenario == "paused" {
					if _, err := d.db.SetControls(ctx, current, true, false); err != nil {
						t.Fatal(err)
					}
				}
				return e, nil
			}, Writer: testMergeWriter(func(ctx context.Context, w platform.MergeWrite) error {
				writes++
				m, err := d.db.MergeIntent(ctx, task.ID)
				if err != nil || m.State != "pending" || !w.Queue || w.PullRequest.HeadSHA != task.HeadSHA {
					t.Fatal("wrong reservation", err)
				}
				return context.DeadlineExceeded
			})}
			submitCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			if scenario == "direct rejection" || scenario == "cancel rejection" {
				e.ConditionalQueue = false
				s.Writer = rejectedWriter{func(_ context.Context, op platform.MergeWrite) error {
					if op.Queue {
						t.Fatal("unexpected queue")
					}
					writes++
					if scenario == "cancel rejection" {
						cancel()
					}
					return nil
				}}
			}
			confirmation, err := s.Readiness(ctx, task)
			if err != nil {
				t.Fatal(err)
			}
			if preview := confirmation.Preview(); preview.Method != "squash" || preview.Queue != e.ConditionalQueue || preview.Checks == "" {
				t.Fatal(preview)
			}
			switch scenario {
			case "rotation":
				s.generation = "replacement"
			case "cancel refresh":
				s.Observe = func(ctx context.Context, _ store.Task) (workflow.MergeEvidence, error) {
					cancel()
					return workflow.MergeEvidence{}, ctx.Err()
				}
			case "observation failed":
				s.Observe = func(context.Context, store.Task) (workflow.MergeEvidence, error) {
					return workflow.MergeEvidence{}, errors.New("private provider detail")
				}
			case "permission lost":
				s.Writer = deniedMerger{s.Writer}
				if _, err := s.Readiness(ctx, task); err == nil {
					t.Fatal("offered confirmation without Merger")
				} else if reason, ok := MergeRefusalReason(err); !ok || !strings.Contains(reason, "Merger") {
					t.Fatal(reason)
				}

			case "cancel receipt":
				s.Writer = receiptWriter{beforeReturn: cancel}
			case "stale receipt":
				s.Writer = receiptWriter{beforeReturn: func() {
					m, err := d.db.MergeIntent(ctx, task.ID)
					if err != nil {
						t.Fatal(err)
					}
					if err := d.db.ObserveMerge(ctx, m, platform.MergeReceipt{ID: "existing", Queued: true}); err != nil {
						t.Fatal(err)
					}
				}}
			case "changed method":
				e.Method = "merge"
			case "changed head":
				e.Change.HeadSHA = task.BaselineSHA
			case "stale review":
				e.ApprovedHead = task.BaselineSHA
			case "revoked":
				e.Authorized = false
			case "writer":
				e.WriterIdle = false
			case "unknown checks":
				e.RequiredChecksSatisfied = false
			case "mandatory queue unavailable":
				e.QueueRequired = true
				e.ConditionalQueue = false
			}
			err = s.Submit(submitCtx, confirmation)
			if scenario == "cancel receipt" {
				if err != nil {
					t.Fatal(err)
				}
				m, err := d.db.MergeIntent(ctx, task.ID)
				if err != nil || m.State != "queued" || m.RequestID != "entry" {
					t.Fatal(m, err)
				}
				if err := s.Submit(ctx, confirmation); err == nil {
					t.Fatal("accepted replay")
				}
				return
			}
			if err == nil {
				t.Fatal("unexpected success")
			}
			uncertain := scenario == "timeout after success" || scenario == "stale receipt"
			if errors.Is(err, ErrMergeUncertain) != uncertain {
				t.Fatal("incorrect uncertain classification", err)
			}
			reason, ok := MergeRefusalReason(err)
			if ok != (!uncertain && scenario != "paused" && scenario != "rotation") || strings.Contains(reason, "private") {
				t.Fatal(scenario, reason, err)
			}
			if err = s.Submit(ctx, confirmation); err == nil {
				t.Fatal("accepted replay")
			}
			if scenario == "direct rejection" || scenario == "cancel rejection" {
				m, err := d.db.MergeIntent(ctx, task.ID)
				if err != nil || m.State != "rejected" || writes != 1 {
					t.Fatal(m, err, writes)
				}
				updated, err := d.db.Task(ctx, task.ProjectID, task.Issue)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = s.Readiness(ctx, updated); err != nil {
					t.Fatal(err)
				}
				return
			}
			if scenario == "stale receipt" {
				m, err := d.db.MergeIntent(ctx, task.ID)
				if err != nil || m.State != "queued" || m.RequestID != "existing" {
					t.Fatal(m, err)
				}
				return
			}
			if scenario == "cancel refresh" {
				m, err := d.db.MergeIntent(ctx, task.ID)
				if err != nil || m.State != "rejected" {
					t.Fatal("cancelled refresh blocked future work", m, err)
				}
			}
			if scenario != "timeout after success" {
				if writes != 0 {
					t.Fatal("unsafe write")
				}
				return
			}
			if writes != 1 {
				t.Fatal(writes)
			}
			current, err := d.db.Task(ctx, d.p.ID, 42)
			if err != nil || current.Phase != "AwaitingMerge" {
				t.Fatal(current.Phase, err)
			}
			if _, err := s.Readiness(ctx, current); err == nil {
				t.Fatal("offered confirmation during reconciliation")
			} else if reason, ok := MergeRefusalReason(err); !ok || !strings.Contains(reason, "reconcile") {
				t.Fatal(reason)
			}
			result, err := d.terminal(ctx, current, platform.Revision{HeadSHA: task.HeadSHA, Merged: true, IssueState: "open"})
			if err != nil || result.Phase != "Done" || result.IssueState != "open" {
				t.Fatal(result, err)
			}
			m, err := d.db.MergeIntent(ctx, task.ID)
			if err != nil || m.State != "merged" {
				t.Fatal(m, err)
			}
		})
	}
}

type recoveryMerger struct {
	t      *testing.T
	want   platform.MergeWrite
	merged bool
}

func (r *recoveryMerger) Submit(context.Context, platform.MergeWrite) (platform.MergeReceipt, error) {
	r.t.Fatal("replayed a write during recovery")
	return platform.MergeReceipt{}, nil
}
func (r *recoveryMerger) QueueResult(context.Context, int64, string) (platform.MergeReceipt, error) {
	r.t.Fatal("queried a missing receipt")
	return platform.MergeReceipt{}, nil
}
func (r *recoveryMerger) ConfirmMerge(_ context.Context, w platform.MergeWrite) (bool, error) {
	if w != r.want {
		r.t.Fatal("lost the original change", w)
	}
	return r.merged, nil
}

func TestInspectLostMergeReceipt(t *testing.T) {
	for _, name := range []string{"direct", "queue"} {
		t.Run(name, func(t *testing.T) {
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
			queue := name == "queue"
			reserved, err := d.db.ReserveMerge(ctx, task, id, queue)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = d.db.SetControls(ctx, reserved, queue, !queue); err != nil {
				t.Fatal(err)
			}
			if err = d.db.Close(); err != nil {
				t.Fatal(err)
			}
			db := openOfflineStore(t, d.home)
			rows, err := db.UnresolvedMerges(ctx, task.ProjectID, task.Target)
			if err != nil || len(rows) != 1 || rows[0].RequestID != "" {
				t.Fatal(rows, err)
			}
			m := rows[0]
			r := &recoveryMerger{t: t, want: platform.MergeWrite{Method: "squash", Identity: id, Queue: queue, PullRequest: platform.PullRequest{Number: task.PullRequest, HeadSHA: task.HeadSHA, Target: task.Target, Branch: task.Branch}}}
			s := MergeService{Store: db, Identity: id, Writer: r}
			if got, err := s.InspectIntent(ctx, m); err != nil || got != "unresolved" {
				t.Fatal(got, err)
			}
			stale := m
			stale.Head = task.BaselineSHA
			if got, err := s.InspectIntent(ctx, stale); err == nil || got != "unresolved" {
				t.Fatal(got, err)
			}
			if got, err := s.ReconcileIntent(ctx, m); err != nil || got != "unresolved" {
				t.Fatal(got, err)
			}
			before, err := db.Task(ctx, task.ProjectID, task.Issue)
			if err != nil {
				t.Fatal(err)
			}
			r.merged = true
			if got, err := s.InspectIntent(ctx, m); err != nil || got != "merged" {
				t.Fatal(got, err)
			}
			if saved, err := db.MergeIntent(ctx, task.ID); err != nil || saved != m {
				t.Fatal("inspection mutated reservation", err)
			}
			if got, err := s.ReconcileIntent(ctx, m); err != nil || got != "merged" {
				t.Fatal(got, err)
			}
			after, err := db.Task(ctx, task.ProjectID, task.Issue)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("retirement changed current task", err)
			}
			if rows, err := db.UnresolvedMerges(ctx, task.ProjectID, task.Target); err != nil || len(rows) != 0 {
				t.Fatal(rows, err)
			}
			if got, err := s.ReconcileIntent(ctx, m); err == nil || got != "unresolved" {
				t.Fatal("accepted stale retirement", got, err)
			}
		})
	}
}
func TestLiveMergeEvidence(t *testing.T) {
	ctx := t.Context()
	d, remote := reviewFixture(t)
	task, err := d.db.Task(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	task, err = d.db.Transition(ctx, task, "AwaitingMerge", "", "")
	if err != nil {
		t.Fatal(err)
	}
	d.cfg.CI.Mode = "disabled"
	remote.revision.Verdict = "APPROVED"
	remote.revision.ReviewObserved = true
	remote.revision.OpenThreads = 0
	remote.ci.State = "passed"
	id := platform.MergeIdentity{Host: d.p.Host, Repository: d.p.Repository, RepositoryID: d.p.RepositoryID, OwnerID: 2, CoderID: d.p.CoderID, ReviewerID: d.p.ReviewerID, MergerID: 88}
	policy := workflow.MergeEvidence{Identity: id, Change: *remote.source.pr, OpenNonDraft: true, Authorized: true, WriterIdle: true, DiscussionsClear: true, RequirementsVerified: true, QueuePolicyKnown: true, ConditionalDirect: true}
	s := MergeService{Writer: testMergeWriter(func(context.Context, platform.MergeWrite) error { t.Fatal("preview wrote"); return nil }), Store: d.db, Identity: id, Observe: func(ctx context.Context, t store.Task) (workflow.MergeEvidence, error) {
		return d.mergeEvidence(ctx, t, policy)
	}}
	if _, err := s.Readiness(ctx, task); err != nil {
		t.Fatal(err)
	}
	remote.ci.State = "absent"
	d.cfg.CI.Timeout = time.Minute
	for _, tc := range []struct {
		mode    string
		started int64
		want    bool
	}{
		{"disabled", 1, false}, {"required", 1, false}, {"auto", 0, false}, {"auto", time.Now().Unix(), false}, {"auto", 1, true},
	} {
		d.cfg.CI.Mode = tc.mode
		observed := task
		observed.CIState, observed.CIStarted = "absent", tc.started
		evidence, err := d.mergeEvidence(ctx, observed, policy)
		if err != nil || evidence.RequiredChecksSatisfied != tc.want {
			t.Fatal(tc, err, evidence.RequiredChecksSatisfied)
		}
	}
	d.cfg.CI.Mode = "disabled"
	remote.ci.State = "infrastructure"
	if _, err := s.Readiness(ctx, task); err == nil {
		t.Fatal("disabled CI waived platform requirements")
	}
	remote.ci.State = "passed"
	remote.revision.MergeUnknown = true
	if _, err := s.Readiness(ctx, task); err == nil {
		t.Fatal("unknown conflict passed")
	}
	remote.revision.MergeUnknown = false
	remote.revision.ReviewObserved = false
	if _, err := s.Readiness(ctx, task); err == nil {
		t.Fatal("stale approval passed")
	}
	remote.revision.ReviewObserved = true
	remote.source.revoked = true
	if _, err := s.Readiness(ctx, task); err == nil {
		t.Fatal("revocation passed")
	}
}

type changedHeadReader struct {
	request string
	result  platform.MergeReceipt
}

func (r *changedHeadReader) ConfirmMerge(context.Context, platform.MergeWrite) (bool, error) {
	return false, store.ErrStale
}

func (r *changedHeadReader) QueueResult(_ context.Context, _ int64, id string) (platform.MergeReceipt, error) {
	r.request = id
	return r.result, nil
}

func TestMergeReservationCleanup(t *testing.T) {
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
	reserved, err := d.db.ReserveMerge(ctx, task, id, true)
	if err != nil {
		t.Fatal(err)
	}
	s := MergeService{Store: d.db, Identity: id}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.submitReserved(cancelled, reserved, platform.MergeWrite{Method: "squash"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	next, err := d.db.ReserveMerge(ctx, reserved, id, true)
	if err != nil {
		t.Fatal("cancelled read blocked a new confirmation", err)
	}
	if err := s.submitReserved(cancelled, reserved, platform.MergeWrite{Method: "squash"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	m, err := d.db.MergeIntent(ctx, task.ID)
	if err != nil || m.Version != next.Version || m.State != "pending" {
		t.Fatal("stale cleanup affected replacement", m, err)
	}
}

func TestMergeFailedRequestAfterHeadChange(t *testing.T) {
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
	reserved, err := d.db.ReserveMerge(ctx, task, id, true)
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.db.MergeIntent(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.db.ObserveMerge(ctx, m, platform.MergeReceipt{ID: "original"}); err != nil {
		t.Fatal(err)
	}
	m.RequestID = "original"
	reader := &changedHeadReader{}
	s := MergeService{Store: d.db, Identity: id, reader: reader}
	for _, r := range []platform.MergeReceipt{{ID: "other", Rejected: true}, {ID: "original", Queued: true}, {ID: "original"}, {ID: "original", Queued: true, Rejected: true}} {
		reader.result = r
		if got, err := s.ReconcileIntent(ctx, m); err == nil || got != "unresolved" {
			t.Fatal(r, got, err)
		}
	}
	reader.result = platform.MergeReceipt{ID: "original", Rejected: true}
	if got, err := s.ReconcileIntent(ctx, m); err != nil || got != "rejected" || reader.request != "original" {
		t.Fatal(got, err, reader.request)
	}
	current, err := d.db.Task(ctx, task.ProjectID, task.Issue)
	if err != nil || current.Phase == "Done" || current.Version != reserved.Version {
		t.Fatal(current, err)
	}
	if rows, err := d.db.UnresolvedMerges(ctx, task.ProjectID, task.Target); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
}
