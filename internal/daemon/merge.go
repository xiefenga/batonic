package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

// ErrMergeUncertain means a write may have reached the platform. Reconcile
// the durable intent before considering another submission.
var ErrMergeUncertain = errors.New("merge outcome uncertain, reconcile with the platform before retrying")

type mergeRefusal string

func (r mergeRefusal) Error() string { return string(r) }

// MergeRefusalReason returns only curated readiness or pre-dispatch guidance.
// Never forward the enclosing error, which may contain private diagnostics.
func MergeRefusalReason(err error) (string, bool) {
	var reason mergeRefusal
	if errors.Is(err, ErrMergeUncertain) || !errors.As(err, &reason) || reason == "" {
		return "", false
	}
	return string(reason), true
}

// MergeWriter is implemented only by dedicated provider Merger clients.
type MergeWriter interface {
	VerifyMethod(context.Context, platform.MergeWrite) error
	Submit(context.Context, platform.MergeWrite) (platform.MergeReceipt, error)
}

type mergeReader interface {
	ConfirmMerge(context.Context, platform.MergeWrite) (bool, error)
	QueueResult(context.Context, int64, string) (platform.MergeReceipt, error)
}

// MergeService has no polling trigger. The caller supplies the registration,
// a fresh authorization and evidence reader, and an isolated write client.
type MergeService struct {
	Store             *store.Store
	Identity          platform.MergeIdentity
	Observe           func(context.Context, store.Task) (workflow.MergeEvidence, error)
	Writer            MergeWriter
	reader            mergeReader
	credentialCurrent func(context.Context) bool
	generation        string
	current           func(context.Context, store.Task, platform.MergeWrite) bool
}

// MergeConfirmation pins the version and operation shown for confirmation.
type MergeConfirmation struct {
	task       store.Task
	write      platform.MergeWrite
	targetSHA  string
	generation string
}

// MergePreview contains only safe facts for the confirmation prompt.
type MergePreview struct {
	Method string
	Queue  bool
	Checks string
}

// Preview returns a copy. A failed readiness check cannot produce a preview.
func (c MergeConfirmation) Preview() MergePreview {
	if !c.write.Valid() {
		return MergePreview{}
	}
	return MergePreview{Method: c.write.Method, Queue: c.write.Queue, Checks: "Required checks satisfied for the confirmed head"}
}

// Readiness checks a live task against a confirmed snapshot without writing.
func (s MergeService) Readiness(ctx context.Context, t store.Task) (MergeConfirmation, error) {
	if s.Store == nil {
		return MergeConfirmation{}, store.ErrStale
	}
	intent, err := s.Store.MergeIntent(ctx, t.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return MergeConfirmation{}, err
	}
	if err == nil && intent.State != "rejected" {
		return MergeConfirmation{}, mergeRefusal("reconcile the previous merge with the platform")
	}
	return s.check(ctx, t)
}

func (s MergeService) check(ctx context.Context, t store.Task) (MergeConfirmation, error) {
	var none MergeConfirmation
	if s.Observe == nil || s.Store == nil || t.Phase != "AwaitingMerge" || t.Paused || t.Revoked || t.Cancelled || t.Pending || t.CoderID != s.Identity.CoderID {
		return none, store.ErrStale
	}
	e, err := s.Observe(ctx, t)
	if err != nil {
		if reason, ok := MergeRefusalReason(err); ok {
			return none, mergeRefusal(reason)
		}
		return none, mergeRefusal("cannot verify live merge requirements")
	}
	expected := platform.PullRequest{Number: t.PullRequest, HeadSHA: t.HeadSHA, Branch: t.Branch, Target: t.Target}
	w, reason := e.MergeReadiness(s.Identity, expected)
	if reason != "" {
		return none, mergeRefusal(reason)
	}
	if s.Writer == nil || s.Writer.VerifyMethod(ctx, w) != nil {
		return none, mergeRefusal("verify the Merger permission and target merge method or queue policy")
	}
	if s.current != nil && !s.current(ctx, t, w) {
		return none, mergeRefusal("merge authorization or registration changed, confirm again")
	}
	if err = s.Store.MergeRegistration(ctx, t.ProjectID, s.Identity); err != nil {
		return none, err
	}
	current, err := s.Store.Task(ctx, t.ProjectID, t.Issue)
	if err != nil {
		return none, err
	}
	if current.ID != t.ID || current.Version != t.Version || current.HeadSHA != t.HeadSHA || current.Branch != t.Branch || current.Target != t.Target || current.PullRequest != t.PullRequest || current.CoderID != t.CoderID || current.Phase != t.Phase || current.Cancelled || current.Paused || current.Revoked || current.Pending {
		return none, store.ErrStale
	}
	return MergeConfirmation{task: t, write: w, generation: s.generation, targetSHA: e.TargetSHA}, nil
}

// Submit consumes an explicit confirmation. Persist before refreshing facts,
// then compare the selected operation again. Never replay on transport error.
func (s MergeService) Submit(ctx context.Context, confirmation MergeConfirmation) error {
	return s.submit(ctx, confirmation, nil)
}
func (s MergeService) submit(ctx context.Context, confirmation MergeConfirmation, waiting *store.WaitingMerge) error {
	t, confirmed := confirmation.task, confirmation.write
	if confirmation.generation != s.generation || s.Store == nil || s.Writer == nil || s.Observe == nil || !confirmed.Valid() || confirmed.Identity != s.Identity || confirmed.PullRequest != (platform.PullRequest{Number: t.PullRequest, HeadSHA: t.HeadSHA, Branch: t.Branch, Target: t.Target}) {
		return store.ErrStale
	}
	var reserved store.Task
	var err error
	if waiting != nil {
		if waiting.Write != confirmed || waiting.Generation != s.generation {
			return store.ErrStale
		}
		reserved, err = s.Store.ReserveWaitingMerge(ctx, t, *waiting)
	} else {
		reserved, err = s.Store.ReserveMergeMethod(ctx, t, s.Identity, confirmed.Queue, confirmed.Method)
	}
	if err != nil {
		return err
	}
	return s.submitReserved(ctx, reserved, confirmed)
}

func (s MergeService) submitReserved(ctx context.Context, reserved store.Task, confirmed platform.MergeWrite) (err error) {
	// The caller may cancel even the first read after the reservation commits.
	// Only this version, before any possible dispatch, is safe to release.
	dispatched := false
	defer func() {
		if dispatched {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		owned, readErr := s.Store.MergeIntent(cleanup, reserved.ID)
		if readErr != nil {
			err = errors.Join(err, readErr)
			return
		}
		if owned.Version == reserved.Version && owned.State == "pending" && owned.RequestID == "" {
			if releaseErr := s.Store.ObserveMerge(cleanup, owned, platform.MergeReceipt{Rejected: true}); releaseErr != nil {
				err = errors.Join(err, releaseErr)
			}
		}
	}()
	m, err := s.Store.MergeIntent(ctx, reserved.ID)
	if err != nil {
		return err
	}
	if m.Version != reserved.Version || m.State != "pending" || m.Method != confirmed.Method {
		return store.ErrStale
	}
	checked, err := s.check(ctx, reserved)
	w := checked.write
	if err != nil || w != confirmed {
		if err != nil {
			return err
		}
		return mergeRefusal("merge policy changed, confirm the new operation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dispatched = true
	receipt, err := s.Writer.Submit(ctx, w)
	if err != nil {
		return ErrMergeUncertain
	}
	if receipt != (platform.MergeReceipt{}) {
		// Once the provider responds, preserve the result even if the caller left.
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.Store.ObserveMerge(persist, m, receipt); err != nil {
			return ErrMergeUncertain
		}
		if receipt.Rejected {
			return mergeRefusal("platform rejected the merge, refresh the change and confirm again")
		}
	}
	return nil
}

// InspectIntent makes read-only requests against the original change. Only
// merged and rejected are definitive. Never infer rejection from absence.
func (s MergeService) InspectIntent(ctx context.Context, m store.MergeIntent) (string, error) {
	const unknown = "unresolved"
	reader := s.reader
	if reader == nil {
		reader, _ = s.Writer.(mergeReader)
	}
	id := s.Identity
	if reader == nil || s.Store == nil || m.Host != id.Host || m.RepositoryID != id.RepositoryID || m.Repository != id.Repository || m.CoderID != id.CoderID || m.MergerID != id.MergerID || (m.State != "pending" && m.State != "queued") {
		return unknown, store.ErrStale
	}
	if err := s.Store.MergeRegistration(ctx, m.ProjectID, id); err != nil {
		return unknown, err
	}
	verify := func() error {
		current, err := s.Store.MergeIntent(ctx, m.TaskID)
		if err != nil {
			return err
		}
		if current != m {
			return store.ErrStale
		}
		return nil
	}
	if err := verify(); err != nil {
		return unknown, err
	}
	w := platform.MergeWrite{Method: m.Method, Identity: id, Queue: m.Queue, PullRequest: platform.PullRequest{Number: m.PullRequest, Branch: m.Branch, Target: m.Target, HeadSHA: m.Head}}
	merged, confirmErr := reader.ConfirmMerge(ctx, w)
	result := unknown
	switch {
	case confirmErr == nil && merged:
		result = "merged"
	case m.Queue && m.RequestID != "":
		// A changed head prevents merge confirmation but cannot invalidate a
		// definitive rejection of the original asynchronous request.
		r, err := reader.QueueResult(ctx, m.PullRequest, m.RequestID)
		if err != nil {
			return unknown, err
		}
		if r.ID == m.RequestID && r.Rejected && !r.Queued {
			result = "rejected"
		} else if confirmErr == nil && r.ID == m.RequestID && r.Queued && !r.Rejected {
			result = "queued"
		}
	}
	if confirmErr != nil && result != "rejected" {
		return unknown, confirmErr
	}
	if err := verify(); err != nil {
		return unknown, err
	}
	return result, nil
}

// ReconcileIntent persists a fresh inspection without dispatching or changing
// task controls. Only merged and rejected release the original reservation.
func (s MergeService) ReconcileIntent(ctx context.Context, m store.MergeIntent) (string, error) {
	outcome, err := s.InspectIntent(ctx, m)
	if err != nil {
		return "unresolved", err
	}
	switch outcome {
	case "merged":
		err = s.Store.RetireMerge(ctx, m)
	case "queued", "rejected":
		err = s.Store.ObserveMerge(ctx, m, platform.MergeReceipt{ID: m.RequestID, Queued: outcome == "queued", Rejected: outcome == "rejected"})
	}
	if err != nil {
		return "unresolved", err
	}
	return outcome, nil
}
