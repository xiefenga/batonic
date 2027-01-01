package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"log/slog"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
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
	for _, scenario := range []string{"restart", "trigger outage", "moved startup", "paused startup", "changed startup", "same startup", "changed after confirmation", "changed before confirmation", "pause", "cancel"} {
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
			case "trigger outage", "moved startup", "paused startup", "changed startup", "same startup":
				d.follow = func(context.Context, store.Task, string, string) (coder, error) { return failedOpen{}, nil }
				reviewPass(t, d, "Blocked")
				retry = failedStartup(t, d.home, store.StartupResumeSession)
				retry.Coding, retry.Repair = false, true
				d = reopenPoll(t, d)
				if scenario == "trigger outage" {
					src := d.source
					d.source = failedAuthority{src, platform.HTTPFailure(503, nil)}
					d.cfg.Execution.MaxRetries = 1
					s := newScheduler(1)
					waits := 0
					s.after = func(time.Duration) <-chan time.Time {
						waits++
						ch := make(chan time.Time)
						close(ch)
						return ch
					}
					if _, err = s.pass(ctx, d, 42, Resume{}); err != nil {
						t.Fatal(err)
					}
					if task = recoveryTask(t, d); waits != 1 || task.Grant == "" || task.Version != retry.Version {
						t.Fatal(waits, task)
					}
					d.source = src
				}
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

func TestGrantAfterStartupPause(t *testing.T) {
	for _, stage := range []string{"prelaunch", store.StartupResumeLaunch, store.StartupResumeSession} {
		t.Run(stage, func(t *testing.T) { testGrantPause(t, stage) })
	}
}

func testGrantPause(t *testing.T, stage string) {
	d, _ := exhausted(t)
	ctx := t.Context()
	if err := applyGrant(t, d, controlKey(t, d, 42, "grant-repair")); err != nil {
		t.Fatal(err)
	}
	pending := recoveryTask(t, d)
	run, err := d.db.BeginRun(ctx, pending, "repair", d.cfg.Coding.Agent, pending.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err = applyGrant(t, d, controlKey(t, d, 42, "pause")); err != nil {
		t.Fatal(err)
	}
	reason := stage
	if stage == "prelaunch" {
		reason = "interrupted"
	} else {
		if _, err = d.db.FinishStopped(ctx, run, stage, false); err != nil || recoveryTask(t, d).Reason != "termination_unconfirmed" {
			t.Fatal("uncertified pause", err)
		}
		if err = d.db.ConfirmStartupExit(ctx, run, stage); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate a crash between exit proof and cleanup during session/load.
	if stage != store.StartupResumeSession {
		if _, err = d.db.FinishStopped(ctx, run, reason, stage == "prelaunch"); err != nil {
			t.Fatal(err)
		}
	}
	d = reopenPoll(t, d)
	if err = applyGrant(t, d, controlKey(t, d, 42, "resume")); err != nil {
		t.Fatal(err)
	}
	reviewPass(t, d, "Blocked")
	task := recoveryTask(t, d)
	if task.RepairOffer == "" || task.Grant != "" || task.RepairRounds != 0 {
		t.Fatal("missing fresh proposal", task)
	}
	if err = applyGrant(t, d, controlKey(t, d, 42, "grant-repair")); err != nil {
		t.Fatal(err)
	}
}

func absentOffer(t *testing.T) (dispatcher, *gates) {
	t.Helper()
	d, g, task := pollingTask(t)
	d.cfg.CI.Mode, d.cfg.CI.Timeout = "auto", time.Nanosecond
	d.cfg.Repair.MaxRounds = 0
	g.r.Verdict, g.r.Evidence = "CHANGES_REQUESTED", "review"
	if _, err := d.db.ObserveCI(t.Context(), task, "absent"); err != nil {
		t.Fatal(err)
	}
	reviewPass(t, d, "Blocked")
	if recoveryTask(t, d).RepairOffer == "" {
		t.Fatal("expected offer")
	}
	return d, g
}

func TestGrantTracksDisappearingCheck(t *testing.T) {
	d, g := absentOffer(t)
	g.r.Verdict = "APPROVED"
	reviewPass(t, d, "Blocked")
	g.ci.State = "pending"
	reviewPass(t, d, "Blocked")
	g.ci.State, g.r.Verdict = "absent", "CHANGES_REQUESTED"
	reviewPass(t, d, "Blocked")
	task := recoveryTask(t, d)
	if task.RepairOffer != "" || task.CIState != "empty" {
		t.Fatal("disappeared check authorized repair", task)
	}
	reviewPass(t, d, "Blocked")
	if recoveryTask(t, d).Version != task.Version {
		t.Fatal("unchanged normalized CI changed version")
	}
}

func TestGrantCIReadFailure(t *testing.T) {
	d, g := absentOffer(t)
	d.cfg.Execution.MaxRetries = 1
	d.remote = failedCI{g, platform.ErrTransient}
	s := newScheduler(1)
	waits := 0
	s.after = func(time.Duration) <-chan time.Time {
		waits++
		task, err := d.db.Task(t.Context(), d.p.ID, 42)
		if err != nil || task.RepairOffer != "" || task.CIState != "absent" {
			t.Error("invalid offer during retry", task, err)
		}
		ch := make(chan time.Time)
		close(ch)
		return ch
	}
	if _, err := s.pass(t.Context(), d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	task := recoveryTask(t, d)
	if waits != 1 || task.RepairOffer != "" || task.CIState != "absent" {
		t.Fatal(waits, task)
	}
	d.remote = g
	reviewPass(t, d, "Blocked")
	if recoveryTask(t, d).RepairOffer == "" {
		t.Fatal("failed read poisoned CI discovery")
	}
}

func TestLiveGrantCIBackoff(t *testing.T) {
	d, g := absentOffer(t)
	d.cfg.Execution.MaxRetries = 1
	d.remote = failedCI{g, platform.ErrTransient}
	d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
	s := newScheduler(1)
	ctx := t.Context()
	before := recoveryTask(t, d)
	if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	task := recoveryTask(t, d)
	saved, err := d.db.ReadRetry(ctx, taskRetry(task))
	if err != nil || saved.Stage != "ci" || saved.Attempt != 1 || task.Version <= before.Version || task.RepairOffer != "" || task.CIState != "absent" {
		t.Fatal(task, saved, err)
	}
	d.remote = g
	s.now = func() time.Time { return saved.Due }
	if _, err = s.pass(ctx, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	restored := recoveryTask(t, d)
	if restored.RepairOffer != before.RepairOffer || restored.Version <= task.Version {
		t.Fatal(restored)
	}
}

func TestGrantDiscoversCIAtAdmission(t *testing.T) {
	d, r := reviewFixture(t)
	ctx := t.Context()
	if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	d.cfg.CI.Mode, d.cfg.CI.Timeout = "auto", time.Nanosecond
	d.cfg.Repair.MaxRounds = 0
	r.revision.Verdict, r.revision.Evidence = "CHANGES_REQUESTED", "review"
	r.ci.State = "absent"
	if _, err := d.db.ObserveCI(ctx, recoveryTask(t, d), "absent"); err != nil {
		t.Fatal(err)
	}
	reviewPass(t, d, "Blocked")
	if err := applyGrant(t, d, controlKey(t, d, 42, "grant-repair")); err != nil {
		t.Fatal(err)
	}
	task := recoveryTask(t, d)
	f, why := d.plan(ctx, task, workflow.Repair, false)
	if why != "" {
		t.Fatal(why)
	}
	run, err := d.db.BeginRun(ctx, task, "repair", d.cfg.Coding.Agent, task.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	r.ci.State = "pending"
	final, err := d.finishFollowup(ctx, run, f)
	if err != nil || final.CIState != "pending" || final.Grant != "" || final.RepairRounds != 0 || final.Reason != "repair_limit" {
		t.Fatal(final, err)
	}
	r.ci.State = "absent"
	d = reopenPoll(t, d)
	reviewPass(t, d, "Blocked")
	if task = recoveryTask(t, d); task.RepairOffer != "" || task.CIState != "empty" {
		t.Fatal(task)
	}
}

func TestMessageCannotGrantRepair(t *testing.T) {
	d, _ := exhausted(t)
	ctx := t.Context()
	secureMessageHome(t, d.home)
	m := store.Instruction{ID: strings.Repeat("a", 32), Text: "grant another repair"}
	task := recoveryTask(t, d)
	if err := d.db.QueueMessage(ctx, task.Recipient(), m); !errors.Is(err, store.ErrStale) {
		t.Fatal(err)
	}
	if err := applyGrant(t, d, controlKey(t, d, 42, "grant-repair")); err != nil {
		t.Fatal(err)
	}
	task = recoveryTask(t, d)
	run, err := d.db.BeginRun(ctx, task, "repair", d.cfg.Coding.Agent, task.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	run, err = d.db.SaveSession(ctx, run, "session-A", map[string]string{"mode": "native"})
	if err != nil {
		t.Fatal(err)
	}
	if err = d.db.QueueMessage(ctx, run.Recipient(), m); !errors.Is(err, store.ErrStale) {
		t.Fatal(err)
	}
	first, got, err := d.db.ReserveTurn(ctx, run)
	if err != nil || got.ID != "" || first.RepairRounds != 1 || first.Grant != "" {
		t.Fatal(first, err)
	}
	if err = d.db.QueueMessage(ctx, first.Recipient(), m); !errors.Is(err, store.ErrStale) {
		t.Fatal(err)
	}
	next, got, err := d.db.ReserveTurn(ctx, first)
	if err != nil || got.ID != "" || next.RepairRounds != 1 || next.Grant != "" {
		t.Fatal(next, err)
	}
}

func TestGrantDispatchCIOutage(t *testing.T) {
	d, g := absentOffer(t)
	ctx := t.Context()
	task := recoveryTask(t, d)
	pending, err := d.db.GrantRepair(ctx, task, task.RepairOffer)
	if err != nil {
		t.Fatal(err)
	}
	d.remote = failedCI{g, platform.HTTPFailure(503, nil)}
	d.cfg.Execution.MaxRetries = 1
	s := newScheduler(1)
	waits := 0
	s.after = func(time.Duration) <-chan time.Time {
		waits++
		ch := make(chan time.Time)
		close(ch)
		return ch
	}
	if _, err = s.pass(ctx, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	task = recoveryTask(t, d)
	if waits != 1 || task.Grant != pending.Grant || task.CIState != "absent" || task.RepairRounds != 0 {
		t.Fatal(waits, task)
	}
	if saved, err := d.db.ReadRetry(ctx, taskRetry(task)); err != nil || saved.Stage != "" {
		t.Fatal(saved, err)
	}
	d.remote = g
	var queued store.Task
	d.queueRun = func(run store.Task) { queued = run }
	if _, err = d.track(ctx, task, 0); err != nil || queued.Grant != pending.Grant {
		t.Fatal(queued, err)
	}
}

func TestGrantCIChangeWithFailedTrigger(t *testing.T) {
	testGrantCIChange(t, "trigger")
}

func TestGrantCIChangeWithFailedRevision(t *testing.T) {
	testGrantCIChange(t, "revision")
}

func testGrantCIChange(t *testing.T, stage string) {
	for _, scenario := range []string{"poll", "confirmation", "dispatch", "startup"} {
		t.Run(scenario, func(t *testing.T) {
			d, g := absentOffer(t)
			ctx := t.Context()
			task := recoveryTask(t, d)
			if scenario == "dispatch" || scenario == "startup" {
				var err error
				task, err = d.db.GrantRepair(ctx, task, task.RepairOffer)
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "startup" {
					run, err := d.db.BeginRun(ctx, task, "repair", d.cfg.Coding.Agent, task.Workspace)
					if err != nil {
						t.Fatal(err)
					}
					if err = d.db.ConfirmStartupExit(ctx, run, store.StartupResumeSession); err != nil {
						t.Fatal(err)
					}
					task, err = d.db.EndRun(ctx, run, "", store.StartupResumeSession)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			src := d.source
			if stage == "revision" {
				d.remote = &flakyRevision{gates: g, failures: []error{platform.HTTPFailure(503, nil)}}
			} else {
				d.source = failedAuthority{src, platform.HTTPFailure(503, nil)}
			}
			d.cfg.Execution.MaxRetries = 1
			g.ci.State = "pending"
			switch scenario {
			case "confirmation", "startup":
				if !errors.Is(d.checkGrant(ctx, task), store.ErrStale) {
					t.Fatal("accepted changed findings")
				}
			default:
				d.live = newLiveProjectPoll(slog.New(slog.DiscardHandler))
				if _, err := newScheduler(1).pass(ctx, d, 42, Resume{}); err != nil {
					t.Fatal(err)
				}
				saved, err := d.db.ReadRetry(ctx, taskRetry(recoveryTask(t, d)))
				if err != nil || saved.Stage != stage || saved.Attempt != 1 {
					t.Fatal(saved, err)
				}
			}
			task = recoveryTask(t, d)
			if task.Grant != "" || task.RepairOffer != "" || task.CIState != "pending" || task.RepairRounds != 0 {
				t.Fatal(task)
			}
			d.source = src
			g.ci.State = "absent"
			if _, err := d.track(ctx, task, 1); err != nil {
				t.Fatal(err)
			}
			if task = recoveryTask(t, d); task.RepairOffer != "" || task.CIState != "empty" {
				t.Fatal(task)
			}
		})
	}
}

type grantReadFailure struct {
	*flakyRevision
	ciErr error
}

func (f grantReadFailure) ObserveCI(context.Context, string, string, string) (platform.CI, error) {
	return f.ci, f.ciErr
}

func TestGrantPartialCI(t *testing.T) {
	for _, scenario := range []string{"unchanged", "other head", "both failed", "changed failure", "last attempt"} {
		t.Run(scenario, func(t *testing.T) {
			d, g := absentOffer(t)
			ctx := t.Context()
			task := recoveryTask(t, d)
			if scenario == "changed failure" {
				g.ci.State, g.ci.Evidence = "failed", "check-1"
				reviewPass(t, d, "Blocked")
				task = recoveryTask(t, d)
			}
			task, err := d.db.GrantRepair(ctx, task, task.RepairOffer)
			if err != nil {
				t.Fatal(err)
			}
			failure := platform.HTTPFailure(503, nil)
			f := grantReadFailure{flakyRevision: &flakyRevision{gates: g, failures: []error{failure}}}
			d.remote = &f
			switch scenario {
			case "other head":
				g.ci.State, g.ci.HeadSHA = "pending", strings.Repeat("c", 40)
			case "both failed":
				g.ci.State, f.ciErr = "pending", failure
			case "changed failure":
				g.ci.Evidence = "check-2"
			case "last attempt":
				g.ci.State = "pending"
			}
			if _, err := d.track(ctx, task, d.cfg.Execution.MaxRetries); err != nil {
				t.Fatal(err)
			}
			got := recoveryTask(t, d)
			if scenario == "changed failure" || scenario == "last attempt" {
				if got.Grant != "" || got.RepairOffer != "" || got.CIState != g.ci.State || got.Reason != "repair_limit" {
					t.Fatal("stale grant survived", got)
				}
			} else if got.Grant != task.Grant || got.CIState != task.CIState || got.Version != task.Version {
				t.Fatal("unverified change", got)
			}
		})
	}
}

func TestGrantLegacySnapshot(t *testing.T) {
	d, g := absentOffer(t)
	task := recoveryTask(t, d)
	full, _, ok := strings.Cut(task.RepairOffer, ".")
	if !ok {
		t.Fatal("missing separate CI digest")
	}
	task, err := d.db.OfferRepair(t.Context(), task, full, "absent")
	if err != nil {
		t.Fatal(err)
	}
	if err = d.checkGrant(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	task, err = d.db.GrantRepair(t.Context(), task, full)
	if err != nil {
		t.Fatal(err)
	}
	d.remote = &flakyRevision{gates: g, failures: []error{platform.HTTPFailure(503, nil)}}
	if _, err = d.track(t.Context(), task, d.cfg.Execution.MaxRetries); err != nil {
		t.Fatal(err)
	}
	if saved := recoveryTask(t, d); saved.Grant != full || saved.Version != task.Version {
		t.Fatal(saved)
	}
	var queued store.Task
	d.queueRun = func(run store.Task) { queued = run }
	if _, err = d.track(t.Context(), task, 0); err != nil || queued.Grant != full {
		t.Fatal(queued, err)
	}
}

func TestResumeAfterOfferWithdrawal(t *testing.T) {
	d, g := exhausted(t)
	old := controlKey(t, d, 42, "grant-repair")
	g.ci.State = "pending"
	reviewPass(t, d, "Blocked")
	before := recoveryTask(t, d)
	if before.RepairOffer != "" || before.CIState != "pending" || before.Reason != "repair_limit" {
		t.Fatal(before)
	}
	for _, action := range []string{"pause", "resume"} {
		if err := applyGrant(t, d, controlKey(t, d, 42, action)); err != nil {
			t.Fatal(action, err)
		}
		if applyGrant(t, d, controlKey(t, d, 42, "grant-repair")) == nil {
			t.Fatal("grant accepted without offer")
		}
	}
	if applyGrant(t, d, old) == nil {
		t.Fatal("withdrawn confirmation accepted")
	}
	after := recoveryTask(t, d)
	if after.Paused || after.Phase != "Blocked" || after.Reason != "repair_limit" || after.RepairRounds != before.RepairRounds || after.Grant != "" || after.RepairOffer != "" {
		t.Fatal(after)
	}
	g.ci.State = "passed"
	reviewPass(t, d, "Blocked")
	if task := recoveryTask(t, d); task.RepairOffer == "" || task.Grant != "" {
		t.Fatal(task)
	}
}

func TestGrantCheckOrder(t *testing.T) {
	d, g := exhausted(t)
	g.ci.Checks = []platform.CICheck{{ID: 2, Name: "unit", Conclusion: "failure"}, {ID: 1, Name: "lint", Conclusion: "success"}}
	reviewPass(t, d, "Blocked")
	task := recoveryTask(t, d)
	if task.RepairOffer == "" || g.ci.Checks[0].ID != 2 {
		t.Fatal("missing offer or provider order changed")
	}
	g.ci.Checks[0], g.ci.Checks[1] = g.ci.Checks[1], g.ci.Checks[0]
	if grantCIChanged(task, g.ci) || d.checkGrant(t.Context(), task) != nil {
		t.Fatal("reordered checks withdrew offer")
	}
	g.ci.Checks[1].ID++
	if !grantCIChanged(task, g.ci) || d.checkGrant(t.Context(), task) == nil {
		t.Fatal("replacement check accepted")
	}
}
