package daemon

import (
	"context"
	"testing"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func exhausted(t *testing.T) (dispatcher, *offlineTracking) {
	t.Helper()
	d, r := reviewFixture(t)
	if err := d.db.SetEnabled(t.Context(), d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	d.cfg.Repair.MaxRounds = 0
	r.revision.Verdict = "CHANGES_REQUESTED"
	r.revision.Evidence = "review-1"
	r.ci.Evidence = "checks-1"
	reviewPass(t, d, "Blocked")
	if task := recoveryTask(t, d); task.RepairOffer == "" || task.Reason != "repair_limit" {
		t.Fatal(task)
	}
	return d, r
}

func applyGrant(t *testing.T, d dispatcher, c ipc.Control) error {
	return newScheduler(1).control(t.Context(), d.db, c, func(context.Context, int64, string) (dispatcher, error) { return d, nil })
}

func TestGrantRepair(t *testing.T) {
	for _, scenario := range []string{"restart", "moved startup", "paused startup", "changed startup", "same startup", "changed after confirmation", "changed before confirmation", "pause", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			d, r := exhausted(t)
			ctx := t.Context()
			key := controlKey(t, d, 42, "grant-repair")
			if scenario == "changed before confirmation" {
				r.revision.Evidence = "review-2"
				if applyGrant(t, d, key) == nil || recoveryTask(t, d).Grant != "" {
					t.Fatal("stale confirmation")
				}
				return
			}
			if err := applyGrant(t, d, key); err != nil {
				t.Fatal(err)
			}
			d = reopenPoll(t, d)
			if applyGrant(t, d, key) == nil {
				t.Fatal("lost reply replayed")
			}
			task := recoveryTask(t, d)
			if task.Grant == "" || task.RepairRounds != 0 || task.RepairOffer != "" {
				t.Fatal(task)
			}
			status, err := store.ReadStatus(ctx, d.home, false, 42)
			if err != nil || len(status) != 1 || !status[0].GrantPending || status[0].GrantsUsed != 0 || status[0].CanGrant {
				t.Fatal(status, err)
			}
			var retry Resume
			switch scenario {
			case "pause", "cancel":
				if err := applyGrant(t, d, controlKey(t, d, 42, scenario)); err != nil {
					t.Fatal(err)
				}
				if recoveryTask(t, d).Grant != "" {
					t.Fatal("grant survived control")
				}
				return
			case "changed after confirmation":
				r.ci.Evidence = "checks-2"
				reviewPass(t, d, "Blocked")
				if task = recoveryTask(t, d); task.Grant != "" || task.RepairOffer == "" {
					t.Fatal(task)
				}
				return
			case "moved startup", "paused startup", "changed startup", "same startup":
				d.follow = func(context.Context, store.Task, string, string) (coder, error) { return failedOpen{}, nil }
				reviewPass(t, d, "Blocked")
				retry = failedStartup(t, d.home, store.StartupResumeSession)
				retry.Coding, retry.Repair = false, true
				d = reopenPoll(t, d)
				if scenario == "moved startup" {
					r.revision.HeadSHA = r.source.baseline
					rejectStartup(t, d, retry)
					if task = recoveryTask(t, d); task.Grant != "" || task.RepairOffer != "" {
						t.Fatal(task)
					}
					return
				}
				if scenario == "paused startup" {
					for _, action := range []string{"pause", "resume"} {
						if err := applyGrant(t, d, controlKey(t, d, 42, action)); err != nil {
							t.Fatal(err)
						}
					}
					reviewPass(t, d, "Blocked")
					if task = recoveryTask(t, d); task.Grant != "" || task.RepairOffer == "" || task.RepairRounds != 0 {
						t.Fatal(task)
					}
					return
				}
				if scenario == "changed startup" {
					r.ci.Evidence = "checks-2"
					rejectStartup(t, d, retry)
					if task = recoveryTask(t, d); task.Grant != "" || task.RepairOffer == "" || task.Reason != "repair_limit" || task.RepairRounds != 0 {
						t.Fatal(task)
					}
					if err := applyGrant(t, d, controlKey(t, d, 42, "grant-repair")); err != nil {
						t.Fatal(err)
					}
					retry = Resume{}
				}
			}
			d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
				if purpose != "repair" || run.RepairRounds != 0 || run.Grant == "" {
					t.Fatal(run)
				}
				p := &offlineFollowup{offlineTracking: r, run: run, restore: true, ref: agent.Reference{Role: agent.Coder, Agent: r.task.Agent, Workspace: r.task.Workspace, ID: "session-A", Options: map[string]string{"mode": "native"}}}
				p.onRepair = p.publishRepair
				return p, nil
			}
			out, err := d.run(ctx, 42, retry)
			if err != nil || len(out) != 1 || out[0].Rounds != 1 || out[0].Phase != "Reviewing" {
				t.Fatal(out, err)
			}
			rows, err := store.ReadHistory(ctx, d.home, 42, 10)
			if err != nil || len(rows) == 0 || rows[0].GrantPending || rows[0].GrantsUsed != 1 {
				t.Fatal(rows, err)
			}
			r.revision.Verdict = "CHANGES_REQUESTED"
			r.ci.State, r.ci.Evidence = "failed", "checks-3"
			if got := reviewPass(t, d, "Blocked"); got.Reason != "repair_limit" || got.Rounds != 1 {
				t.Fatal(got)
			}
		})
	}
}

func TestConcurrentGrant(t *testing.T) {
	d, _ := exhausted(t)
	task := recoveryTask(t, d)
	peer := reopenPoll(t, d)
	other, _, err := d.db.ClaimConfigured(t.Context(), d.p.ID, 43, task.SettingsDigest)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for _, db := range []*store.Store{d.db, peer.db} {
		go func() { _, e := db.GrantRepair(t.Context(), task, task.RepairOffer); results <- e }()
	}
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatal("expected one grant")
	}
	unchanged, err := d.db.Task(t.Context(), d.p.ID, 43)
	if err != nil || unchanged.Version != other.Version || unchanged.Grant != "" || unchanged.RepairRounds != 0 {
		t.Fatal(unchanged, err)
	}
}
