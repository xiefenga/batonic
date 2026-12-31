package daemon

import (
	"context"
	"strings"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

// RepairPreview verifies an offline proposal under the caller's polling lock.
func RepairPreview(ctx context.Context, db *store.Store, home string, c ipc.Control, prepare func(context.Context, *store.Store, string, string) (Target, error)) (string, error) {
	if c.Action != "check-repair" {
		return "", store.ErrStale
	}
	return newScheduler(1).repairGrant(ctx, db, c, controlLoader(db, home, prepare))
}

// Exclude mutable display data and run IDs. A session startup retry creates
// another run for the same repair. Confirmation separately binds the old run.
func (d dispatcher) repairEvidence(t store.Task, r platform.Revision, ci platform.CI) string {
	return platform.EvidenceDigest(t.ID, t.ProjectID, t.Issue, t.PullRequest, t.SettingsDigest, t.HeadSHA, t.RepairRounds, d.cfg.Repair.MaxRounds, d.cfg.CI, r.TargetSHA, r.Verdict, r.Findings, ci)
}

func (s *scheduler) repairGrant(ctx context.Context, db *store.Store, c ipc.Control, load projectLoader) (string, error) {
	t, err := db.Task(ctx, c.Project, c.Issue)
	if err != nil || t.ID != c.Task || t.Version != c.Version || t.Phase != "Blocked" || t.Reason != "repair_limit" || t.Cancelled || t.Paused || t.Grant != "" || t.PullRequest <= 0 {
		return "", store.ErrStale
	}
	prior, err := db.Recovery(ctx, t)
	if err != nil || !prior.Exited {
		return "", store.ErrStale
	}
	paths, err := db.Enabled(ctx)
	if err != nil || paths[c.Project] == "" {
		return "", store.ErrStale
	}
	d, err := load(ctx, c.Project, paths[c.Project])
	if err != nil || d.p.ID != c.Project || t.RepairRounds < d.cfg.Repair.MaxRounds {
		return "", store.ErrStale
	}
	evidence, err := d.checkRepair(ctx, t)
	if err != nil {
		return "", err
	}
	snapshot := platform.EvidenceDigest(t.Version, t.RunID, evidence)
	if c.Action == "check-repair" {
		return snapshot, nil
	}
	if c.Action != "grant-repair" || c.Snapshot != snapshot {
		return "", store.ErrStale
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if q := s.projects[c.Project]; q != nil {
		if _, busy := q.seen[c.Issue]; busy {
			return "", store.ErrStale
		}
	}
	if p, ok := s.settings[c.Project]; ok && !p.cfg.SamePolicy(d.cfg) {
		return "", store.ErrStale
	}
	_, err = db.GrantRepair(ctx, t, d.cfg.Repair.MaxRounds, evidence)
	return "", err
}

// Preview and confirmation both re-read native facts. Avoid updating title,
// target tracking or status evidence when the user merely checks eligibility.
func (d dispatcher) checkRepair(ctx context.Context, t store.Task) (string, error) {
	f, why := d.plan(ctx, t, workflow.Repair, t.CIState == "failed")
	if why != "" || !f.clean(ctx, t) {
		return "", store.ErrStale
	}
	if ok, err := d.checkAuthority(ctx, t, false); err != nil || !ok {
		return "", store.ErrStale
	}
	t.Phase = "Repairing" // require exact linkage and the current GitLab receipt
	r, err := d.inspectRevision(ctx, t, false)
	if err != nil || r.Merged || r.Closed || !strings.EqualFold(r.IssueState, "open") {
		return "", store.ErrStale
	}
	var ci platform.CI
	if d.cfg.CI.Mode != "disabled" {
		ci, err = d.ci(ctx, t)
		if err != nil || ci.State == "absent" && t.CIState != "absent" {
			return "", store.ErrStale
		}
		t.CIState = ci.State
	}
	if d.evaluate(t, r, ci, t.CIStarted == 0, true).Reason != "repair_limit" || !d.compatible(ctx, t) {
		return "", store.ErrStale
	}
	return d.repairEvidence(t, r, ci), nil
}
