package daemon

import (
	"context"
	"strings"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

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
	return platform.EvidenceDigest(t.ID, t.ProjectID, t.Issue, t.PullRequest, t.Branch, t.Target, t.RepairRounds, t.SettingsDigest,
		d.p.ReviewerID, d.cfg.CI, d.cfg.Repair, r.HeadSHA, r.BaseSHA, r.TargetSHA, r.Verdict, r.Evidence, ci)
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
		return store.ErrStale
	}
	ok, authErr := d.authority(ctx, t)
	if authErr != nil || !d.compatible(ctx, t) {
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
