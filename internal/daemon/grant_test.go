package daemon

import (
	"context"
	"testing"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/store"
)

func TestGrantRechecks(t *testing.T) {
	for _, mode := range []string{"changed findings", "changed head", "session change", "dispatch"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d, r := reviewFixture(t)
			d.cfg.Repair.MaxRounds = 0
			r.revision.Verdict = "CHANGES_REQUESTED"
			r.revision.Findings = "original"
			if got := reviewPass(t, d, "Blocked"); got.Reason != "repair_limit" {
				t.Fatal(got)
			}
			s := newScheduler(1)
			load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
			c := controlKey(t, d, 42, "check-repair")
			if _, err := s.repairGrant(ctx, d.db, c, load); err == nil {
				t.Fatal("disabled project")
			}
			if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
				t.Fatal(err)
			}
			snapshot, err := s.repairGrant(ctx, d.db, c, load)
			if err != nil || snapshot == "" {
				t.Fatal("preview", err)
			}
			c.Action, c.Snapshot = "grant-repair", snapshot
			r.revision.Findings = "replacement"
			if err = s.control(ctx, d.db, c, load); err == nil {
				t.Fatal("confirmed different findings")
			}
			r.revision.Findings = "original"
			if err = s.control(ctx, d.db, c, load); err != nil {
				t.Fatal(err)
			}
			if err = s.control(ctx, d.db, c, load); err == nil {
				t.Fatal("duplicate grant")
			}
			switch mode {
			case "changed findings":
				r.revision.Findings = "new"
			case "changed head":
				r.revision.HeadSHA = r.source.baseline
			case "session change", "dispatch":
				d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
					if purpose != "repair" || run.Grant == "" {
						t.Fatal("unexpected launch")
					}
					p := &offlineFollowup{offlineTracking: r, run: run, restore: true, ref: agent.Reference{Agent: run.Agent, Role: agent.Coder, Workspace: path, ID: "session-A", Options: map[string]string{"mode": "native"}}}
					if mode == "session change" {
						r.revision.Findings = "during open"
					}
					p.onRepair = p.publishRepair
					return p, nil
				}
				if mode == "session change" {
					if got := reviewPass(t, d, "Blocked"); got.Rounds != 0 || got.Reason != "repair_limit" {
						t.Fatal(got)
					}
					c = controlKey(t, d, 42, "check-repair")
					c.Snapshot, err = s.repairGrant(ctx, d.db, c, load)
					if err != nil {
						t.Fatal(err)
					}
					c.Action = "grant-repair"
					if err = s.control(ctx, d.db, c, load); err != nil {
						t.Fatal(err)
					}
				}
				if got := reviewPass(t, d, "Reviewing"); got.Rounds != 1 {
					t.Fatal(got)
				}
				r.revision.Verdict, r.ci.State = "CHANGES_REQUESTED", "failed"
				if got := reviewPass(t, d, "Blocked"); got.Reason != "repair_limit" || got.Rounds != 1 {
					t.Fatal(got)
				}
				return
			}
			if got := reviewPass(t, d, "Blocked"); got.Rounds != 0 || recoveryTask(t, d).Grant != "" {
				t.Fatal(got)
			}
		})
	}
}
