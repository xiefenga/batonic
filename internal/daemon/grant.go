package daemon

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

// Check enumeration order is not evidence. Keep the provider's display
// order untouched while comparing full snapshots and partial CI reads.
func grantCI(ci platform.CI) platform.CI {
	ci.Checks = slices.Clone(ci.Checks)
	slices.SortFunc(ci.Checks, func(a, b platform.CICheck) int {
		return cmp.Or(cmp.Compare(a.ProviderID, b.ProviderID), cmp.Compare(a.ID, b.ID),
			cmp.Compare(a.Name, b.Name), cmp.Compare(a.Requirement, b.Requirement), cmp.Compare(a.Conclusion, b.Conclusion))
	})
	return ci
}

// Bind only durable task identity and provider facts. Versions change during
// admission, and a startup retry gets a new run ID on the same revision.
func (d dispatcher) repairSnapshot(t store.Task, r platform.Revision, ci platform.CI) string {
	if r.Closed || r.Merged || !strings.EqualFold(r.IssueState, "open") || r.Evidence == "" || ci.State == "failed" && ci.Evidence == "" {
		return ""
	}
	if d.cfg.CI.Mode != "disabled" {
		if ci.State == "absent" && t.CIState != "absent" {
			return ""
		}
		t.CIState = ci.State
	}
	if d.evaluate(t, r, ci.HeadSHA, t.CIStarted == 0, true).Reason != "repair_limit" {
		return ""
	}
	ci = grantCI(ci)
	full := platform.EvidenceDigest(t.ID, t.ProjectID, t.Issue, t.PullRequest, t.Branch, t.Target, t.RepairRounds, t.SettingsDigest,
		d.p.ReviewerID, d.cfg.CI, d.cfg.Repair, r.HeadSHA, r.BaseSHA, r.TargetSHA, r.Verdict, r.Evidence, ci)
	// Earlier offers and grants used only the full digest. Revalidate them
	// normally without changing their identity on a complete read.
	if t.Grant == full || t.RepairOffer == full {
		return full
	}
	return full + "." + platform.EvidenceDigest(ci)
}

// A failed revision lookup cannot establish eligibility, but a successful
// check lookup can independently disprove the authorized CI snapshot.
func grantCIChanged(t store.Task, ci platform.CI) bool {
	if ci.HeadSHA != t.HeadSHA || ci.State == "" {
		return false
	}
	if ci.State != t.CIState {
		return true
	}
	snapshot := t.Grant
	if snapshot == "" {
		snapshot = t.RepairOffer
	}
	if snapshot == "" {
		return false
	}
	_, digest, ok := strings.Cut(snapshot, ".")
	if !ok {
		// Legacy grants cannot establish that failed checks are identical.
		return ci.State == "failed"
	}
	return digest != platform.EvidenceDigest(grantCI(ci))
}

func (d dispatcher) grantRepair(ctx context.Context, t store.Task) error {
	f, why := d.plan(ctx, t, workflow.Repair, t.CIState == "failed")
	if why != "" || !f.clean(ctx, t) {
		return store.ErrStale
	}
	if err := d.checkGrant(ctx, t); err != nil {
		return err
	}
	_, err := d.observations.commit(func() (store.Task, error) { return d.db.GrantRepair(ctx, t, t.RepairOffer) })
	return err
}

// A retry after a certified startup failure still needs the exact findings.
// Retire a replaced authorization and its reservation in the same transaction.
func (d dispatcher) checkGrant(ctx context.Context, t store.Task) error {
	observed := t
	observed.Phase = "Repairing"
	r, ci, err := d.observe(ctx, observed, 0)
	if err != nil && !triggerRevoked(r, err) {
		if grantCIChanged(t, ci) {
			if _, e := d.offerRepair(ctx, t, "", ci.State); e != nil {
				return e
			}
		}
		return store.ErrStale
	}
	ok, authErr := d.authority(ctx, t)
	if authErr != nil {
		if _, e := d.withdrawChangedGrant(ctx, t, r, ci, authErr); e != nil {
			return e
		}
		return store.ErrStale
	}
	if !d.compatible(ctx, t) {
		return store.ErrStale
	}
	digest := ""
	if err == nil && ok {
		digest = d.repairSnapshot(t, r, ci)
	}
	if digest == "" || digest != t.RepairOffer && digest != t.Grant {
		if _, err = d.offerRepair(ctx, t, digest, ci.State); err != nil {
			return err
		}
		return store.ErrStale
	}
	return nil
}

func (d dispatcher) offerRepair(ctx context.Context, t store.Task, digest, state string) (store.Task, error) {
	return d.observations.commit(func() (store.Task, error) { return d.db.OfferRepair(ctx, t, digest, state) })
}

// A trigger failure cannot authorize a new offer. Keep an existing grant
// only when the independently verified revision and checks still match.
func (d dispatcher) withdrawChangedGrant(ctx context.Context, t store.Task, r platform.Revision, ci platform.CI, cause error) (store.Task, error) {
	if t.Grant != "" && platform.Retryable(cause) && d.repairSnapshot(t, r, ci) == t.Grant {
		return t, nil
	}
	state := ""
	if ci.HeadSHA == t.HeadSHA {
		state = ci.State
	}
	return d.offerRepair(ctx, t, "", state)
}

// grantRetry binds the scheduler's retry to the exact withdrawal transaction.
type grantRetry struct {
	retryRead
	task store.Task
}

func (r grantRetry) Unwrap() error { return r.retryRead }

func (d dispatcher) grantTriggerFailure(ctx context.Context, t store.Task, r platform.Revision, ci platform.CI, cause error, attempt int) (Result, error) {
	next, err := d.withdrawChangedGrant(ctx, t, r, ci, cause)
	if err != nil {
		return Result{}, err
	}
	if platform.Retryable(cause) && attempt < d.cfg.Execution.MaxRetries {
		return Result{}, grantRetry{retryRead{"trigger", cause}, next}
	}
	return result(next), nil
}
