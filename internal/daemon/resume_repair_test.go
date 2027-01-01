package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/store"
)

func TestInterruptedRepair(t *testing.T) {
	t.Run("immediate exit", func(t *testing.T) { interruptedRepair(t, false, false, false) })
	t.Run("surviving child", func(t *testing.T) { interruptedRepair(t, true, false, false) })
	t.Run("certified", func(t *testing.T) { interruptedRepair(t, false, true, false) })
}

func TestInterruptedGrantedRepair(t *testing.T) {
	interruptedRepair(t, false, false, true)
}

func interruptedRepair(t *testing.T, survivor, certified, granted bool) {
	ctx := t.Context()
	d, r := reviewFixture(t)
	d.cfg.Repair.MaxRounds = 1
	ok := func(task store.Task, err error) store.Task {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	task := recoveryTask(t, d)
	task = ok(d.db.ObserveCI(ctx, task, "failed"))
	review := ok(d.db.BeginRun(ctx, task, "review", d.cfg.Review.Agent, t.TempDir()))
	review = ok(d.db.SaveSession(ctx, review, "review-A", nil))
	review = ok(d.db.StartTurn(ctx, review))
	if granted {
		if err := d.db.ConfirmExit(ctx, review); err != nil {
			t.Fatal(err)
		}
	}
	task = ok(d.db.EndRun(ctx, review, task.HeadSHA, ""))
	r.revision.Verdict = "CHANGES_REQUESTED"
	if granted {
		d.cfg.Repair.MaxRounds = 0
		r.revision.Evidence, r.ci.Evidence = "review-1", "ci-1"
		r.revision.TargetSHA = task.BaselineSHA
		reviewPass(t, d, "Blocked")
		task = recoveryTask(t, d)
		task = ok(d.db.GrantRepair(ctx, task, task.RepairOffer))
	}
	active := ok(d.db.BeginRun(ctx, task, "repair", d.cfg.Coding.Agent, task.Workspace))
	if err := d.db.RecordTree(ctx, active, "fixture"); err != nil {
		t.Fatal(err)
	}
	active = ok(d.db.SaveSession(ctx, active, "session-A", map[string]string{"mode": "native"}))
	active = ok(d.db.StartTurn(ctx, active))
	path := active.Workspace
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(path, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("change.txt", "resolved\n")
	acceptanceGit(t, path, "add", "change.txt")
	write("change.txt", "unstaged\n")
	write("additional", "keep")
	admin := acceptanceGit(t, path, "rev-parse", "--absolute-git-dir")
	if err := os.WriteFile(filepath.Join(admin, "MERGE_HEAD"), []byte(task.BaselineSHA+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d = reopenPoll(t, d)
	if err := d.db.RecoverOwners(ctx, func(key string) bool { return key == "fixture" }); err != nil {
		t.Fatal(err)
	}
	task = recoveryTask(t, d)
	if task.Reason != "interrupted" || task.RepairRounds != 1 {
		t.Fatal(task)
	}
	// Lose the next supervisor before StartTurn or after ConfirmExit but before EndRun.
	reserved := ok(d.db.ResumeRepair(ctx, task, task.BaselineSHA))
	if err := d.db.RecordTree(ctx, reserved, "second"); err != nil {
		t.Fatal(err)
	}
	if certified {
		reserved = ok(d.db.StartTurn(ctx, reserved))
		if err := d.db.ConfirmExit(ctx, reserved); err != nil {
			t.Fatal(err)
		}
	}
	d = reopenPoll(t, d)
	d.source = pushedSource{r.source, task.HeadSHA}
	r.revision.Conflict, r.revision.TargetSHA = true, task.BaselineSHA
	if survivor {
		if err := d.db.RecoverOwners(ctx, func(string) bool { return false }); err != nil {
			t.Fatal(err)
		}
		if res, err := d.pollTask(ctx, recoveryTask(t, d), 0); err != nil || res.Reason != terminationUnconfirmed {
			t.Fatal("surviving child", res, err)
		}
		d = reopenPoll(t, d)
	}
	if err := d.db.RecoverOwners(ctx, func(key string) bool {
		if certified {
			t.Fatal("probed certified repair")
		}
		return key == "second"
	}); err != nil {
		t.Fatal(err)
	}
	if survivor || certified {
		if res, err := d.pollTask(ctx, recoveryTask(t, d), 0); err != nil || res.Reason != "interrupted" {
			t.Fatal("confirmed exit", res, err)
		}
	}
	if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	scheduler := newScheduler(1)
	load := func(context.Context, int64, string) (dispatcher, error) { return d, nil }
	if !survivor && !certified {
		// This zero-turn continuation already inherits a prompted repair.
		// Neither task show nor a submitted retry may invalidate its scoped command.
		key := controlKey(t, d, 42, "retry")
		for _, probe := range []bool{true, false} {
			result, err := scheduler.retryAdmission(ctx, d.db, key, load, probe)
			if !errors.Is(err, store.ErrStale) || result.Step != "" || result.Queued {
				t.Errorf("retry probe=%t: got %+v, %v", probe, result, err)
			}
			got := recoveryTask(t, d)
			if got.Version != key.Version || got.RetryStep != "" || got.RunID != reserved.RunID {
				t.Fatalf("retry probe=%t changed continuation: version=%d step=%q", probe, got.Version, got.RetryStep)
			}
		}
	}
	if err := scheduler.control(ctx, d.db, controlKey(t, d, 42, "pause"), load); err != nil {
		t.Fatal(err)
	}
	wrong := recoveryTask(t, d)
	wrong.SessionID = "another-session"
	if d.canResume(ctx, wrong) {
		t.Fatal("accepted wrong binding")
	}
	if err := scheduler.control(ctx, d.db, controlKey(t, d, 42, "resume"), load); err != nil {
		t.Fatal("unpause", err)
	}
	task = recoveryTask(t, d)
	rows, err := store.ReadStatus(ctx, d.home, true, 42)
	if err != nil || len(rows) != 1 || !rows[0].ResumeRepair || task.Turns != reserved.Turns || task.SessionID != active.SessionID || task.RepairRounds != 1 {
		t.Fatal(rows, task, err)
	}
	request := Resume{Run: task.RunID, Version: task.Version, SHA: task.HeadSHA, ContinueRepair: true}
	d.source = pushedSource{r.source, strings.Repeat("b", 40)}
	if _, err := d.resumeRepair(ctx, task, request); !errors.Is(err, store.ErrStale) {
		t.Fatal("partial push", err)
	}
	d.source = pushedSource{r.source, task.HeadSHA}
	r.revision.Conflict = true
	stale := task
	stale.SessionID = "another-session"
	if _, err := d.resumeRepair(ctx, stale, request); !errors.Is(err, store.ErrStale) {
		t.Fatal("wrong binding", err)
	}
	r.revision.TargetSHA = strings.Repeat("c", 40)
	if _, err := d.resumeRepair(ctx, task, request); !errors.Is(err, store.ErrStale) {
		t.Fatal("changed target", err)
	}
	r.revision.TargetSHA = task.BaselineSHA
	d.follow = func(ctx context.Context, run store.Task, purpose, path string) (coder, error) {
		if _, err := d.workspaceEnv(ctx, run, purpose, path, nil, nil); err != nil {
			t.Fatal(err)
		}
		p := &offlineFollowup{offlineTracking: r, run: run, restore: true, ref: agent.Reference{Agent: task.Agent, Role: agent.Coder, Workspace: path, ID: "session-A", Options: task.Options}}
		p.onRepair = func() {
			if fixtureGit(ctx, t, path, "show", ":change.txt") != "resolved" || !d.tree(42).ResolvedMerge(ctx, path, task.BaselineSHA) {
				t.Fatal("staged resolution lost")
			}
			for name, want := range map[string]string{"change.txt": "unstaged\n", "additional": "keep"} {
				b, err := os.ReadFile(filepath.Join(path, name))
				if err != nil || string(b) != want {
					t.Fatal("lost work", err)
				}
			}
			current := ok(d.db.Task(ctx, d.p.ID, 42))
			guard := &turnGuard{d: d, run: run, resumeTarget: task.BaselineSHA}
			guard.turn.Store(&current)
			if guard.allowToken(ctx) {
				t.Fatal("released write access before merge commit")
			}
			fixtureGit(ctx, t, path, "add", "additional", "change.txt")
			fixtureGit(ctx, t, path, "commit", "-m", "finish interrupted work")
			if !guard.allowToken(ctx) {
				t.Fatal("verified resolution refused")
			}
			head := fixtureGit(ctx, t, path, "rev-parse", "HEAD")
			r.source.pr.HeadSHA = head
			r.revision.HeadSHA, r.revision.Conflict, r.revision.Verdict = head, false, ""
		}
		return p, nil
	}
	if granted {
		r.revision.Evidence = "changed"
		if _, err := d.resumeRepair(ctx, task, request); !errors.Is(err, store.ErrStale) {
			t.Fatal("accepted changed evidence", err)
		}
		r.revision.Evidence = "review-1"
	}
	res, err := d.resumeRepair(ctx, task, request)
	if err != nil || res.Phase != "Reviewing" || res.Reason != "" {
		t.Fatal(res, err)
	}
	next := recoveryTask(t, d)
	if granted {
		history, err := store.ReadHistory(ctx, d.home, 42, 1)
		if err != nil || len(history) != 1 || history[0].GrantsUsed != 1 || history[0].Grants != 1 || history[0].GrantPending {
			t.Fatal(history, err)
		}
	}
	if next.HeadSHA == task.HeadSHA || next.RunID == task.RunID || next.RepairRounds != 1 || next.SessionID != task.SessionID || next.Turns != 1 {
		t.Fatal(next)
	}
	if _, err = d.resumeRepair(ctx, task, request); !errors.Is(err, store.ErrStale) {
		t.Fatal("duplicate", err)
	}
}
