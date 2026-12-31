package daemon

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

// Model the managed fetch helper waiting for a child that inherits its pipes.
// Killing the helper leaves the child able to write until the test closes stdin.
func TestFetchHelper(t *testing.T) {
	switch os.Args[len(os.Args)-1] {
	case "fetch-transport":
		_, _ = io.WriteString(os.Stderr, "fatal: unable to access 'https://bot:secret@example.invalid/': The requested URL returned error: 503\n")
		os.Exit(128)
	case "fetch-error":
		os.Exit(128)
	case "fetch-helper", "fetch-orphan":
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFetchHelper$", "--", "fetch-child")
		child.Stdin, child.Stdout = os.Stdin, os.Stdout
		if os.Args[len(os.Args)-1] == "fetch-orphan" {
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			os.Exit(128)
		}
		if err := child.Run(); err != nil {
			t.Fatal(err)
		}
	case "fetch-child":
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
}

func TestInterruptedFetchBlocksReplacement(t *testing.T) {
	t.Run("deadline", func(t *testing.T) { checkInterruptedFetch(t, false) })
	t.Run("independent_kill", func(t *testing.T) { checkInterruptedFetch(t, true) })
}

func checkInterruptedFetch(t *testing.T, killHelper bool) {
	d, c := acceptanceFixture(t, "main")
	input, send, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = send.Close(); _ = input.Close() }()
	recv, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = output.Close(); _ = recv.Close() }()

	starts := 0
	if !killHelper {
		d.cfg.Execution.Timeout = 3 * time.Second
	}
	d.start = func(ctx context.Context, task store.Task) (coder, error) {
		starts++
		_, err := d.workspaceEnv(ctx, task, "implement", task.Workspace, nil, func(string, string) error {
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFetchHelper$", "--", "fetch-helper")
			cmd.Env = []string{}
			cmd.Stdin, cmd.Stdout = input, output
			if !killHelper {
				return cmd.Run()
			}
			if err := cmd.Start(); err != nil {
				return err
			}
			_ = input.Close()
			_ = output.Close()
			// Wait for a round trip through the child before killing only its parent.
			_, writeErr := send.Write([]byte("a"))
			var ack [1]byte
			_, readErr := io.ReadFull(recv, ack[:])
			killErr := cmd.Process.Kill()
			waitErr := cmd.Wait()
			var exit *exec.ExitError
			if writeErr != nil || readErr != nil || ack[0] != 'a' || killErr != nil || ctx.Err() != nil || !errors.As(waitErr, &exit) {
				t.Errorf("expected a killed helper with a live context: %v %v %v %v %v", writeErr, readErr, killErr, waitErr, ctx.Err())
			}
			return waitErr
		})
		return nil, err
	}
	s := newScheduler(1)
	out, err := s.pass(t.Context(), d, 42, Resume{})
	_ = input.Close()
	_ = output.Close()
	if err != nil || len(out) != 1 {
		t.Fatal(out, err)
	}
	if out[0].Reason != terminationUnconfirmed {
		t.Fatal(out)
	}
	retry := failedStartup(t, d.home, terminationUnconfirmed)
	if _, err := s.pass(t.Context(), d, 42, retry); !errors.Is(err, agent.ErrTerminationUnconfirmed) {
		t.Fatal(err)
	}
	d.db = c.observer
	rejectStartup(t, d, retry)
	if starts != 1 {
		t.Fatal("replacement launched")
	}
	// Probe after both refusals. A reply proves its child survived.
	if _, err = send.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	_ = send.Close()
	reply, err := io.ReadAll(recv)
	if err != nil || string(reply) != "x" {
		t.Fatal("expected a surviving fetch child", err)
	}
}

// The helper exits with the same status as a completed Git failure, but a
// child still holds the input pipe. The supervisor must check the whole tree.
func TestFetchExitWithLiveChild(t *testing.T) {
	input, send, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = send.Close(); _ = input.Close() }()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFetchHelper$", "--", "fetch-orphan")
	cmd.Env = []string{}
	cmd.Stdin = input
	err = agent.RunFetch(cmd)
	if !errors.Is(err, agent.ErrTerminationUnconfirmed) || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 128 {
		t.Fatal(cmd.ProcessState, err)
	}
}

func failFetch(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFetchHelper$", "--", "fetch-transport")
	cmd.Env = []string{}
	return agent.RunFetch(cmd)
}

func transientStart(d dispatcher) func(context.Context, store.Task) (coder, error) {
	return func(ctx context.Context, task store.Task) (coder, error) {
		_, err := d.workspaceEnv(ctx, task, "implement", task.Workspace, nil, func(string, string) error { return failFetch(ctx) })
		return nil, err
	}
}

func (s *offlineSource) VerifyCoder(context.Context) error {
	if s.revoked {
		return store.ErrStale
	}
	return nil
}

func (s *offlineSource) VerifyFetchAdvance(context.Context, string, string, string) error {
	return store.ErrStale
}

type advancingSource struct {
	*offlineSource
	from string
}

func (s advancingSource) VerifyFetchAdvance(_ context.Context, _, from, to string) error {
	if s.from != from || s.baseline != to {
		return store.ErrStale
	}
	return nil
}

func advanceRemote(t *testing.T, dir, base string) string {
	t.Helper()
	tree := acceptanceGit(t, dir, "rev-parse", base+"^{tree}")
	tip := acceptanceGit(t, dir, "commit-tree", tree, "-p", base, "-m", "target advance")
	acceptanceGit(t, dir, "update-ref", "refs/heads/main", tip, base)
	return tip
}

type movingFetchTarget struct {
	advancingSource
	reads int
}

func (s *movingFetchTarget) BranchSHA(ctx context.Context, repo, target string) (string, error) {
	s.reads++
	if s.reads > 1 {
		return strings.Repeat("e", 40), nil
	}
	return s.advancingSource.BranchSHA(ctx, repo, target)
}

func TestFetchAdvance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	start := d.start
	d.start = transientStart(d)
	now := time.Unix(1800000000, 0)
	d.now = func() time.Time { return now }
	s := newScheduler(1)
	if _, err := s.pass(ctx, d, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	retry := failedStartup(t, d.home, store.StartupFetch)
	failed := recoveryTask(t, d)
	if failed.FetchCategory != "transport" || failed.FetchDue != now.Add(d.cfg.Execution.RetryInterval).UnixMilli() || s.active != 0 {
		t.Fatal(failed)
	}
	d.db = openOfflineStore(t, d.home)
	d.start = start
	c.after = (*offlineCoder).publish
	c.source.baseline = advanceRemote(t, c.remote, retry.SHA)
	d.source = advancingSource{c.source, ""}
	rejectStartup(t, d, retry)
	moving := &movingFetchTarget{advancingSource: advancingSource{c.source, retry.SHA}}
	probe := d
	probe.source = moving
	probe.remote = advancingTarget{next: map[string]string{c.source.baseline: strings.Repeat("e", 40)}}
	rejectStartup(t, probe, retry)
	if moving.reads < 2 || recoveryTask(t, d).RunID != failed.RunID {
		t.Fatal("target changed during fetch checks", moving.reads)
	}
	d.source = advancingSource{c.source, retry.SHA}
	bad := retry
	bad.SHA = c.source.baseline
	rejectStartup(t, d, bad)
	c.source.revoked = true
	rejectStartup(t, d, retry)
	c.source.revoked = false
	c.source.issue.Body = "Target branch: release"
	rejectStartup(t, d, retry)
	c.source.issue.Body = ""
	c.source.pr = &platform.PullRequest{Number: 7}
	rejectStartup(t, d, retry)
	c.source.pr = nil
	if err := os.MkdirAll(failed.Workspace, 0700); err != nil {
		t.Fatal(err)
	}
	rejectStartup(t, d, retry)
	if err := os.Remove(failed.Workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := d.run(ctx, 42, Resume{}); err != nil || recoveryTask(t, d).RunID != failed.RunID {
		t.Fatal("early retry", err)
	}
	now = time.UnixMilli(failed.FetchDue)
	if _, err := d.run(ctx, 0, Resume{}); err != nil {
		t.Fatal(err)
	}
	got := recoveryTask(t, d)
	if got.Phase != "Reviewing" || got.BaselineSHA != c.source.baseline || c.starts != 1 || c.turns != 1 || c.writes != 1 || got.RepairRounds != 0 {
		t.Fatal(got)
	}
	rejectStartup(t, d, retry)
	// Another target advance after the verified retry must restore observation
	// without prompting a second Coder or starting a Reviewer on this pass.
	if _, err := d.db.Transition(ctx, got, "Blocked", "uncertain", ""); err != nil {
		t.Fatal(err)
	}
	d, r := trackingFixture(t, d, c)
	r.revision.TargetSHA = strings.Repeat("a", 40)
	reviewPass(t, d, "Reviewing")
	restored := recoveryTask(t, d)
	if restored.RunID != got.RunID || restored.BaselineSHA != got.BaselineSHA || c.starts != 1 || c.turns != 1 {
		t.Fatal(restored)
	}
}

func TestFetchBudget(t *testing.T) {
	t.Parallel()
	for _, limit := range []int{0, 3} {
		d, _ := acceptanceFixture(t, "main")
		d.cfg.Execution.MaxRetries = limit
		d.start = transientStart(d)
		now := time.Unix(1800000000, 0)
		d.now = func() time.Time { return now }
		var last int64
		for attempt := 0; attempt <= limit; attempt++ {
			d.db = openOfflineStore(t, d.home)
			if _, err := d.run(t.Context(), 42, Resume{}); err != nil {
				t.Fatal(err)
			}
			got := recoveryTask(t, d)
			if got.RunID == last || got.FetchAttempt != attempt || got.RepairRounds != 0 || got.Reason != store.StartupFetch {
				t.Fatal(got)
			}
			last = got.RunID
			if attempt == limit {
				if got.FetchDue != 0 {
					t.Fatal(got)
				}
			} else {
				now = now.Add(d.cfg.Execution.RetryInterval << attempt)
				if got.FetchDue != now.UnixMilli() {
					t.Fatal(got)
				}
			}
		}
		now = now.Add(time.Hour)
		if _, err := d.run(t.Context(), 42, Resume{}); err != nil || recoveryTask(t, d).RunID != last {
			t.Fatal("budget reset", err)
		}
	}
}

type revokingAdvance struct {
	advancingSource
	checks int
}

func (s *revokingAdvance) VerifyFetchAdvance(ctx context.Context, repo, from, to string) error {
	s.checks++
	if s.checks == 2 {
		s.revoked = true
	}
	return s.advancingSource.VerifyFetchAdvance(ctx, repo, from, to)
}

func TestFetchDispatchGuard(t *testing.T) {
	t.Parallel()
	d, c := acceptanceFixture(t, "main")
	start := d.start
	d.start = transientStart(d)
	ctx := t.Context()
	if _, err := d.run(ctx, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	failed := recoveryTask(t, d)
	c.source.baseline = advanceRemote(t, c.remote, failed.BaselineSHA)
	d.start = start
	d.source = advancingSource{c.source, failed.BaselineSHA}
	paused, err := d.db.SetControls(ctx, failed, true, false)
	if err != nil || !d.canResume(ctx, paused) {
		t.Fatal(err)
	}
	resumed, err := d.db.SetControls(ctx, paused, false, false)
	if err != nil || resumed.FetchDue != 0 || recoveryTask(t, d).FetchDue != 0 {
		t.Fatal(resumed, err)
	}
	d.source = &revokingAdvance{advancingSource: advancingSource{c.source, failed.BaselineSHA}}
	retry := failedStartup(t, d.home, store.StartupFetch)
	out, err := d.run(ctx, 42, retry)
	if err != nil || len(out) != 1 || out[0].Phase != "Blocked" || c.starts != 0 || c.turns != 0 {
		t.Fatal(out, err)
	}
	rejectStartup(t, d, retry)
}

func TestFetchMissingRegisteredTree(t *testing.T) {
	t.Parallel()
	d, c := acceptanceFixture(t, "main")
	tree := d.tree(42)
	ctx := t.Context()
	path, err := tree.FetchBaseline(ctx, c.source.baseline, func(dir, ref string) error { return c.fetchCommand(ctx, dir, "main", ref).Run() })
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+"-saved"); err != nil {
		t.Fatal(err)
	}
	if tree.CodingAbsent(ctx, c.source.baseline) {
		t.Fatal("lost registration treated as absent")
	}
}

type fetchReadFixture struct {
	*offlineSource
	issueError    error
	verifyFailure int
}

func (s *fetchReadFixture) RecheckIssue(ctx context.Context, repo string, issue int64, labels []string) (platform.Issue, error) {
	if s.issueError != nil {
		return platform.Issue{}, s.issueError
	}
	return s.offlineSource.RecheckIssue(ctx, repo, issue, labels)
}

func (s *fetchReadFixture) VerifyCoder(ctx context.Context) error {
	if s.verifyFailure > 0 {
		s.verifyFailure--
		if s.verifyFailure == 0 {
			return platform.ErrTransient
		}
	}
	return s.offlineSource.VerifyCoder(ctx)
}

func TestFetchReadBudget(t *testing.T) {
	t.Parallel()
	d, c := acceptanceFixture(t, "main")
	d.cfg.Execution.MaxRetries = 4
	d.start = transientStart(d)
	now := time.Unix(1800000000, 0)
	d.now = func() time.Time { return now }
	src := &fetchReadFixture{offlineSource: c.source}
	d.source = src
	var prior int64
	for attempt := 0; attempt <= 4; attempt++ {
		switch attempt {
		case 1:
			src.issueError = platform.WithRetryHint(platform.ErrRateLimit, http.Header{"Retry-After": {"600"}}, now)
		case 2:
			src.issueError = nil
			src.verifyFailure = 1
		case 3:
			src.verifyFailure = 2
		}
		if _, err := d.run(t.Context(), 42, Resume{}); err != nil {
			t.Fatal(err)
		}
		d.db = openOfflineStore(t, d.home)
		task := recoveryTask(t, d)
		readOnly := attempt == 1 || attempt == 2
		if (task.RunID == prior) != readOnly || task.Reason != store.StartupFetch || task.FetchAttempt != attempt || task.RepairRounds != 0 || task.Turns != 0 {
			t.Fatal(attempt, task)
		}
		prior = task.RunID
		delay := d.cfg.Execution.RetryInterval << attempt
		if attempt == 1 {
			delay = 10 * time.Minute
		}
		now = now.Add(delay)
		if attempt < 4 && task.FetchDue != now.UnixMilli() || attempt == 4 && task.FetchDue != 0 {
			t.Fatal(attempt, task)
		}
	}
	if _, err := d.run(t.Context(), 42, Resume{}); err != nil || recoveryTask(t, d).RunID != prior {
		t.Fatal("retry budget reset", err)
	}
}

func (s *offlineSource) CheckFetchWork(ctx context.Context, repo string, issue int64, target, _, _ string) error {
	pr, err := s.DiscoverPullRequest(ctx, repo, issue, target, "", "")
	if pr != nil {
		return store.ErrStale
	}
	return err
}

type mergedFetchSource struct {
	advancingSource
	checks int
	t      *testing.T
}

func (s *mergedFetchSource) CheckFetchWork(_ context.Context, _ string, issue int64, target, initial, tip string) error {
	if issue != 42 || target != "release/1.5" || initial != s.from || tip != s.baseline || initial == tip {
		s.t.Fatal("lost the target or original fetch interval")
	}
	s.checks++
	switch s.checks {
	case 1:
		return nil
	case 2:
		return platform.ErrTransient
	default:
		return store.ErrStale
	}
}

func TestFetchMergedDuringBackoff(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, c := acceptanceFixture(t, "release/1.5")
	start := d.start
	d.start = transientStart(d)
	d.cfg.Execution.MaxRetries = 3
	now := time.Unix(1800000000, 0)
	d.now = func() time.Time { return now }
	if _, err := d.run(ctx, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	failed := recoveryTask(t, d)
	c.source.baseline = strings.Repeat("b", 40)
	src := &mergedFetchSource{advancingSource: advancingSource{c.source, failed.BaselineSHA}, t: t}
	d.source, d.start = src, start
	now = time.UnixMilli(failed.FetchDue)
	if _, err := d.run(ctx, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	d.db = openOfflineStore(t, d.home)
	reserved := recoveryTask(t, d)
	if reserved.FetchDue == 0 || reserved.BaselineSHA != src.baseline || reserved.RunID == failed.RunID || src.checks != 2 {
		t.Fatal(reserved)
	}
	now = time.UnixMilli(reserved.FetchDue)
	if _, err := d.run(ctx, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	if got := recoveryTask(t, d); got.RunID != reserved.RunID || got.Phase != "Blocked" || got.FetchDue != 0 || src.checks != 3 || c.starts != 0 || c.turns != 0 {
		t.Fatal(got)
	}
}

func TestFetchDependencyPermissionStopsRetry(t *testing.T) {
	t.Parallel()
	d, c := acceptanceFixture(t, "main")
	d.start = transientStart(d)
	now := time.Unix(1800000000, 0)
	d.now = func() time.Time { return now }
	if _, err := d.run(t.Context(), 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	failed := recoveryTask(t, d)
	if failed.FetchDue == 0 {
		t.Fatal(failed)
	}
	now = time.UnixMilli(failed.FetchDue)
	src := &dependencySource{offlineSource: c.source, failure: platform.ErrPermission}
	d.source = src
	for range 2 {
		if _, err := d.run(t.Context(), 42, Resume{}); err != nil {
			t.Fatal(err)
		}
		d.db = openOfflineStore(t, d.home)
		if got := recoveryTask(t, d); got.FetchDue != 0 || got.RunID != failed.RunID || got.Phase != "Blocked" || c.starts != 0 {
			t.Fatal(got)
		}
		src.failure = nil
	}
}

func TestFetchDependencyWait(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, c := acceptanceFixture(t, "main")
	start := d.start
	d.start = transientStart(d)
	now := time.Unix(1800000000, 0)
	d.now = func() time.Time { return now }
	if _, err := d.run(ctx, 42, Resume{}); err != nil {
		t.Fatal(err)
	}
	failed := recoveryTask(t, d)
	now = time.UnixMilli(failed.FetchDue)
	src := &dependencySource{offlineSource: c.source, links: map[int64][]int64{42: {41}}}
	d.source, d.start = src, start
	c.after = (*offlineCoder).publish
	for _, r := range []Resume{failedStartup(t, d.home, store.StartupFetch), {}} {
		out, err := d.run(ctx, 42, r)
		if err != nil || len(out) != 1 || out[0].Phase != "Waiting" || out[0].Reason != "awaiting merge #41" {
			t.Fatal(out, err)
		}
		if got := recoveryTask(t, d); got.Version != failed.Version || got.RunID != failed.RunID || got.FetchDue != failed.FetchDue || c.starts != 0 {
			t.Fatal(got)
		}
	}
	src.links = nil
	out, err := d.run(ctx, 42, Resume{})
	if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || c.turns != 1 {
		t.Fatal(out, err)
	}
}

type lateFetchBlocker struct {
	*dependencySource
	checks int
}

func (s *lateFetchBlocker) Blockers(ctx context.Context, repo string, issue int64) ([]platform.Dependency, error) {
	if issue == 42 {
		s.checks++
		if s.checks == 2 {
			s.links = map[int64][]int64{42: {41}}
		}
	}
	return s.dependencySource.Blockers(ctx, repo, issue)
}

func TestFetchDependencyAfterReservation(t *testing.T) {
	for _, mode := range []string{"automatic", "explicit"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d, c := acceptanceFixture(t, "main")
			start := d.start
			d.start = transientStart(d)
			d.cfg.Execution.MaxRetries = 1
			if mode == "explicit" {
				d.cfg.Execution.MaxRetries = 0
			}
			now := time.Unix(1800000000, 0)
			d.now = func() time.Time { return now }
			if _, err := d.run(ctx, 42, Resume{}); err != nil {
				t.Fatal(err)
			}
			failed := recoveryTask(t, d)
			old := failedStartup(t, d.home, store.StartupFetch)
			var retry Resume
			if mode == "explicit" {
				retry = old
			} else {
				now = time.UnixMilli(failed.FetchDue)
			}
			src := &lateFetchBlocker{dependencySource: &dependencySource{offlineSource: c.source}}
			d.source, d.start = src, start
			c.after = (*offlineCoder).publish
			out, err := d.run(ctx, 42, retry)
			if err != nil || len(out) != 1 || out[0].Phase != "Waiting" || out[0].Reason != "awaiting merge #41" || src.checks != 2 {
				t.Fatal(out, err, src.checks)
			}
			d.db = openOfflineStore(t, d.home)
			waiting := recoveryTask(t, d)
			if waiting.RunID == failed.RunID || waiting.Reason != store.StartupFetch || waiting.FetchDue != failed.FetchDue ||
				waiting.FetchAttempt != failed.FetchAttempt || waiting.FetchCategory != failed.FetchCategory || waiting.Turns != 0 || c.starts != 0 {
				t.Fatal(waiting)
			}
			rejectStartup(t, d, old)
			src.links = nil
			if mode == "explicit" {
				if _, err := d.run(ctx, 0, Resume{}); err != nil || c.starts != 0 {
					t.Fatal("unexpected automatic retry", err)
				}
				retry = failedStartup(t, d.home, store.StartupFetch)
			}
			var issue int64
			if mode == "explicit" {
				issue = 42
			}
			out, err = d.run(ctx, issue, retry)
			if err != nil || len(out) != 1 || out[0].Phase != "Reviewing" || c.starts != 1 || c.turns != 1 || c.writes != 1 {
				t.Fatal(out, err, c.starts, c.turns)
			}
		})
	}
}
