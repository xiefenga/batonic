package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/store"
)

func failedStartup(t *testing.T, home string, reason string) Resume {
	t.Helper()
	rows, err := store.ReadStatus(t.Context(), home, false, 42)
	if err != nil || len(rows) != 1 || rows[0].Reason != reason || rows[0].Status != "blocked" {
		t.Fatal(rows, err)
	}
	s := rows[0]
	return Resume{Run: s.RunID, Version: s.Version, Coding: s.Role == "Coder", SHA: s.Revision}
}

func rejectStartup(t *testing.T, d dispatcher, r Resume) {
	t.Helper()
	if _, err := d.run(t.Context(), 42, r); !errors.Is(err, store.ErrStale) {
		t.Fatal("expected stale retry", err)
	}
}

func TestStartupBeforeCodingTree(t *testing.T) {
	t.Parallel()
	d, c := acceptanceFixture(t, "main")
	ctx := t.Context()
	launch := d.start
	d.start = func(context.Context, store.Task) (coder, error) { return nil, errors.New("sensitive diagnostics") }
	for range 2 {
		out, err := d.run(ctx, 42, Resume{})
		if err != nil || len(out) != 1 || out[0].Reason != store.StartupLaunch {
			t.Fatal(out, err)
		}
	}
	r := failedStartup(t, d.home, store.StartupLaunch)
	path, err := d.tree(42).CodingPath(ctx, r.SHA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("expected absent coding tree")
	}
	stale := r
	stale.Version++
	rejectStartup(t, d, stale)
	stale = r
	stale.Coding = false
	rejectStartup(t, d, stale)
	c.source.revoked = true
	rejectStartup(t, d, r)
	c.source.revoked = false
	c.source.ambiguous = true
	rejectStartup(t, d, r)
	c.source.ambiguous = false
	// A subsequent read-only fetch can also fail before tree creation.
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		_, err := d.workspaceEnv(ctx, task, "implement", task.Workspace, nil, func(string, string) error {
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFetchHelper$", "--", "fetch-error")
			cmd.Env = []string{}
			err := agent.RunFetch(cmd)
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 128 {
				t.Errorf("expected a completed fetch with exit code 128, got %v", err)
			}
			return err
		})
		return nil, err
	}
	if _, err := d.run(ctx, 42, r); err != nil {
		t.Fatal(err)
	}
	rejectStartup(t, d, r)
	r = failedStartup(t, d.home, store.StartupFetch)
	d.start = launch
	c.after = (*offlineCoder).publish
	d.db = c.observer
	out, err := d.run(ctx, 42, r)
	if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || c.starts != 1 || c.turns != 1 || c.writes != 1 {
		t.Fatal(out, err)
	}
	rejectStartup(t, d, r)
}

type failedOpen struct {
	coder
	closeErr error
}

func (p failedOpen) Open(context.Context, *agent.Reference, func(context.Context, agent.Reference) error) (agent.Reference, error) {
	return agent.Reference{}, errors.New("private session response")
}
func (p failedOpen) Close() error { return p.closeErr }

func TestStartupReview(t *testing.T) {
	t.Parallel()
	d, r := reviewFixture(t)
	ctx := t.Context()
	var path string
	d.follow = func(_ context.Context, _ store.Task, _ string, dir string) (coder, error) {
		path = dir
		return failedOpen{}, nil
	}
	reviewPass(t, d, "Blocked")
	retry := failedStartup(t, d.home, store.StartupSession)
	r.source.ambiguous = true
	rejectStartup(t, d, retry)
	r.source.ambiguous = false
	r.revision.Verdict = "APPROVED"
	rejectStartup(t, d, retry)
	r.revision.Verdict = ""
	dirty := filepath.Join(path, "dirty")
	if err := os.WriteFile(dirty, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	rejectStartup(t, d, retry)
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	d.follow = func(_ context.Context, run store.Task, _ string, dir string) (coder, error) {
		return &offlineFollowup{offlineTracking: r, run: run, ref: agent.Reference{Role: agent.Reviewer, Agent: run.Agent, Workspace: dir, ID: "new"}}, nil
	}
	out, err := d.run(ctx, 42, retry)
	if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || r.revision.Verdict != "CHANGES_REQUESTED" {
		t.Fatal(out, err)
	}
	rejectStartup(t, d, retry)
}

func TestStartupUnconfirmedClose(t *testing.T) {
	t.Parallel()
	d, _ := acceptanceFixture(t, "main")
	d.start = func(context.Context, store.Task) (coder, error) {
		return failedOpen{closeErr: errors.New("unknown")}, nil
	}
	if out, err := d.run(t.Context(), 42, Resume{}); err != nil || len(out) != 1 || out[0].Reason != terminationUnconfirmed {
		t.Fatal(out, err)
	}
	rejectStartup(t, d, failedStartup(t, d.home, terminationUnconfirmed))
}

func TestStartupRefusesUnsafeFailures(t *testing.T) {
	for _, err := range []error{agent.ErrTerminationUnconfirmed, agent.ErrPermission, agent.ErrOptions, errReviewPreparation, errWorkspace} {
		if store.StartupFailure(startupReason(err, false, false)) || store.StartupFailure(startupReason(err, true, true)) {
			t.Fatal(err)
		}
	}
}

func TestRepairStartup(t *testing.T) {
	t.Parallel()
	d, r := reviewFixture(t)
	ctx := t.Context()
	d.follow = func(_ context.Context, run store.Task, _ string, path string) (coder, error) {
		return &offlineFollowup{offlineTracking: r, run: run, ref: agent.Reference{Role: agent.Reviewer, Agent: run.Agent, Workspace: path, ID: "review"}}, nil
	}
	reviewPass(t, d, "Reviewing")
	d.follow = func(context.Context, store.Task, string, string) (coder, error) { return failedOpen{}, nil }
	reviewPass(t, d, "Blocked")
	retry := failedStartup(t, d.home, store.StartupResumeSession)
	rejectStartup(t, d, retry)
	retry.Repair = true
	retry.Coding = false
	r.source.revoked = true
	rejectStartup(t, d, retry)
	r.source.revoked = false
	r.source.ambiguous = true
	rejectStartup(t, d, retry)
	r.source.ambiguous = false
	r.revision.BaseSHA = retry.SHA
	rejectStartup(t, d, retry)
	r.revision.BaseSHA = r.source.baseline
	r.revision.HeadSHA = r.source.baseline
	rejectStartup(t, d, retry)
	r.revision.HeadSHA = retry.SHA
	r.revision.TargetSHA = strings.Repeat("a", 40)
	d = reopenPoll(t, d)
	d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
		if purpose != "repair" || run.RepairRounds != 0 {
			t.Fatal("changed writer or spent round")
		}
		p := &offlineFollowup{offlineTracking: r, run: run, restore: true, ref: agent.Reference{Role: agent.Coder, Agent: r.task.Agent, Workspace: r.task.Workspace, ID: "session-A", Options: map[string]string{"mode": "native"}}}
		p.onRepair = p.publishRepair
		return p, nil
	}
	out, err := d.run(ctx, 42, retry)
	if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || out[0].Rounds != 1 {
		t.Fatal(out, err)
	}
	rejectStartup(t, d, retry)
}

func TestRepairRetryRequiresCurrentCI(t *testing.T) {
	t.Parallel()
	d, r := reviewFixture(t)
	d.cfg.CI.Mode = "auto"
	d.cfg.CI.Timeout = time.Nanosecond
	r.ci.State = "absent"
	d.follow = func(_ context.Context, run store.Task, _ string, path string) (coder, error) {
		return &offlineFollowup{offlineTracking: r, run: run, ref: agent.Reference{Role: agent.Reviewer, Agent: run.Agent, Workspace: path, ID: "review"}}, nil
	}
	reviewPass(t, d, "Reviewing")
	launches := 0
	d.follow = func(context.Context, store.Task, string, string) (coder, error) { launches++; return failedOpen{}, nil }
	reviewPass(t, d, "Blocked")
	retry := failedStartup(t, d.home, store.StartupResumeSession)
	retry.Coding, retry.Repair = false, true
	d.cfg.CI.Mode = "required"
	rejectStartup(t, d, retry)
	saved := recoveryTask(t, d)
	if launches != 1 || saved.RunID != retry.Run || saved.Version != retry.Version || saved.RepairRounds != 0 || saved.Turns != 0 {
		t.Fatal(saved, launches)
	}
}
