package daemon

import (
	"context"

	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

func (d dispatcher) repairRefs(ctx context.Context, t store.Task, tip string) bool {
	v, ok := d.source.(fetchVerifier)
	if !ok || !d.registered(ctx) || v.VerifyCoder(ctx) != nil {
		return false
	}
	head, err := d.source.BranchSHA(ctx, d.p.Repository, t.Branch)
	if err != nil || head != t.HeadSHA {
		return false
	}
	target, err := d.source.BranchSHA(ctx, d.p.Repository, t.Target)
	return err == nil && target == tip
}

func (d dispatcher) resumeRepair(ctx context.Context, t store.Task, r Resume) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	if t.Version != r.Version || t.RunID != r.Run || t.HeadSHA != r.SHA || t.Phase != "Blocked" || t.Reason != "interrupted" || t.Paused || t.Cancelled || t.Revoked || t.RepairRounds < 1 || t.RunWorkspace != t.Workspace || t.Branch == t.Target || !d.compatible(ctx, t) {
		return Result{}, store.ErrStale
	}
	proof, err := d.db.Recovery(ctx, t)
	if err != nil || !proof.Exited || !proof.IsRepair() || proof.Baseline != t.HeadSHA || !d.exactRun(ctx, t, proof) {
		return Result{}, store.ErrStale
	}
	tip, err := d.db.RepairTarget(ctx, t)
	if err != nil || !d.repairRefs(ctx, t, tip) {
		return Result{}, store.ErrStale
	}
	prior := t
	prior.RepairRounds--
	f, why := d.plan(ctx, prior, workflow.Repair, d.cfg.CI.Mode != "disabled" && t.CIState == "failed")
	if why != "" || f.prior == nil || f.prior.ID != t.SessionID {
		return Result{}, store.ErrStale
	}
	f.prepared, f.resumeTarget = true, tip
	f.resumeGrant, err = d.db.SpentRepairGrant(ctx, t)
	if err != nil {
		return Result{}, err
	}
	f.messages.Initial = "Continue the interrupted repair in this session. Inspect existing edits, staged resolution and remote effects first. Preserve all work, resume unfinished tests and never repeat completed writes.\n" + f.messages.Initial
	observed := t
	observed.Phase = "Repairing"
	if _, why = d.beforeTurn(ctx, observed, &f); why != "" || !d.compatible(ctx, t) {
		return Result{}, store.ErrStale
	}
	active, err := d.db.ResumeRepair(ctx, t, tip)
	if err != nil {
		return Result{}, err
	}
	next, err := d.finishFollowup(ctx, active, f)
	return result(next), err
}
