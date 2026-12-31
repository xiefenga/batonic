package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

type queueRemover interface {
	WithdrawQueue(context.Context, platform.MergeWrite, string, func() bool) bool
}

const unconfirmed = "removal-unconfirmed"

// Only the original automatic reservation is eligible for withdrawal.
// Never release a target on a timeout, an absent entry or an unrelated receipt.
func (s *scheduler) withdraw(ctx context.Context, db *store.Store, home string, m store.MergeIntent, open mergeFactory) string {
	if !m.Automatic || m.State == "rejected" {
		return "disabled"
	}
	if m.State == "merged" {
		return "already-merged"
	}
	if db.WithdrawAutomatic(ctx, m) != nil {
		return unconfirmed
	}
	release, ok := s.tryMergeTarget(project{Host: m.Host, RepositoryID: m.RepositoryID}, m.Target)
	if !ok {
		return unconfirmed
	}
	defer release()
	deny := func(context.Context, store.Task) (string, bool) { return "", false }
	svc, err := open(ctx, db, home, m.ProjectID, deny)
	if err != nil {
		return unconfirmed
	}
	return svc.withdraw(ctx, m)
}

func (svc MergeService) withdraw(ctx context.Context, m store.MergeIntent) string {
	state, err := svc.ReconcileIntent(ctx, m)
	if err != nil {
		return unconfirmed
	}
	switch state {
	case "merged":
		return "already-merged"
	case "rejected":
		return "removed"
	case "queued":
		m.State = "queued"
	default:
		// GitHub can acknowledge immediate admission without an async UUID.
		if !m.Queue || m.State != "queued" || m.RequestID != "" {
			return unconfirmed
		}
	}
	client, ok := svc.Writer.(queueRemover)
	if !ok || svc.reader == nil {
		return unconfirmed
	}
	w := platform.MergeWrite{Identity: svc.Identity, Queue: true, Method: m.Method, PullRequest: platform.PullRequest{Number: m.PullRequest, Branch: m.Branch, Target: m.Target, HeadSHA: m.Head}}
	removed := client.WithdrawQueue(ctx, w, m.RequestID, func() bool {
		return svc.credentialCurrent != nil && svc.credentialCurrent(ctx) && svc.Store.MergeRegistration(ctx, m.ProjectID, svc.Identity) == nil && svc.Store.ClaimWithdrawal(ctx, m) == nil
	})
	// After confirmed removal, finish the read and local update even if the
	// caller disconnected. Never detach the provider mutation itself.
	if removed {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	merged, err := svc.reader.ConfirmMerge(ctx, w)
	if err != nil {
		return unconfirmed
	}
	if merged {
		if svc.Store.RetireMerge(ctx, m) == nil {
			return "already-merged"
		}
		return unconfirmed
	}
	if removed && svc.Store.ObserveMerge(ctx, m, platform.MergeReceipt{ID: m.RequestID, Rejected: true}) == nil {
		return "removed"
	}
	return unconfirmed
}

func (s *scheduler) withdrawTask(ctx context.Context, db *store.Store, home string, id int64) string {
	m, err := db.MergeIntent(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return "disabled"
	}
	if err != nil {
		return unconfirmed
	}
	return s.withdraw(ctx, db, home, m, NewMergeService)
}

// DisableWithdrawals runs under the exclusive polling lock after disablement.
func DisableWithdrawals(ctx context.Context, db *store.Store, home, path string) []string {
	rows, err := db.AutomaticReservations(ctx, path)
	if err != nil {
		return []string{"Automatic merge removal unconfirmed. Verify the platform."}
	}
	s := newScheduler(1)
	var messages []string
	for _, row := range rows {
		outcome := s.withdrawTask(ctx, db, home, row.TaskID)
		messages = append(messages, fmt.Sprintf("Issue #%d automatic merge: %s", row.Issue, outcome))
	}
	return messages
}

func (s *scheduler) checkWithdrawals(ctx context.Context, d dispatcher, open mergeFactory) error {
	rows, err := d.db.AutomaticReservations(ctx, d.p.Path)
	if err != nil {
		return err
	}
	for _, row := range rows {
		m, err := d.db.MergeIntent(ctx, row.TaskID)
		if err != nil {
			return err
		}
		if m.Version != row.Version || m.ProjectID != d.p.ID || !m.Automatic {
			continue
		}
		task, err := d.db.Task(ctx, d.p.ID, row.Issue)
		if err != nil {
			return err
		}
		method, ok := s.autoMergeAuthorized(ctx, d.db, d.home, task, m.ConsentRevision)
		if row.Withdraw || !ok || method != m.Method || task.HeadSHA != m.Head || task.Target != m.Target || task.PullRequest != m.PullRequest || task.Branch != m.Branch {
			s.withdraw(ctx, d.db, d.home, m, open)
		}
	}
	return nil
}
