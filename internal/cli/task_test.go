package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/daemon"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

type taskBrowser struct{ opened string }

func (b *taskBrowser) open(_ context.Context, url string) error {
	b.opened = url
	return nil
}

func TestIssueControls(t *testing.T) {
	ctx := t.Context()
	home := logTestHome(t)
	t.Setenv("BATONIC_HOME", home)
	db, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var paths []string
	for i, name := range []string{"alex/first", "alex/second"} {
		root, _, err := checkoutRoot(ctx, testCheckout(t))
		if err != nil {
			t.Fatal(err)
		}
		p := offlineProject(root)
		p.RepositoryID, p.Repository = int64(i+1), name
		id, err := db.Register(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = db.Claim(ctx, id, 148); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, root)
	}
	sub := filepath.Join(paths[0], "sub dir")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	var browser taskBrowser
	run := func(ok bool, apply liveControl, args ...string) string {
		t.Helper()
		var out strings.Builder
		cmd := taskCommand(browser.open, apply)
		cmd.SetIn(strings.NewReader("yes\n"))
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		if err := cmd.ExecuteContext(t.Context()); (err == nil) != ok {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	if s := run(true, nil, "show", "148"); !strings.Contains(s, "alex/first#148") || !strings.Contains(s, "Pending") || !strings.Contains(s, "Project disabled") || strings.Contains(s, "second") {
		t.Fatal(s)
	}
	run(true, nil, "open", "148", "--project", paths[1])
	if browser.opened != "https://github.com/alex/second/issues/148" {
		t.Fatal(browser.opened)
	}
	run(false, nil, "show", "148", "--project", testCheckout(t))
	run(false, nil, "cancel", "148")
	run(false, nil, "retry", "148")
	run(true, nil, "pause", "148")
	run(false, nil, "resume", "148")
	// Lose the lock before the response. Even then a timeout must not trigger an offline write.
	lock, err := acquirePollingLock()
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	run(false, func(_ context.Context, h string, c ipc.Control) error {
		calls++
		if h != home || c != (ipc.Control{Project: 1, Issue: 148, Task: 1, Version: 2, Action: "cancel"}) {
			t.Fatal(h, c)
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		return context.DeadlineExceeded
	}, "cancel", "148", "--yes")
	if calls != 1 {
		t.Fatal(calls)
	}
	run(false, controlEndpoint.Apply, "cancel", "148", "--yes", "--live")
	run(false, func(ctx context.Context, h string, c ipc.Control) error {
		old, err := db.Task(ctx, 1, 148)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.SetControls(ctx, old, false, false); err != nil {
			t.Fatal(err)
		}
		return daemon.Control(ctx, db, h, c, preparePoll)
	}, "cancel", "148", "--yes", "--live")
	run(true, nil, "cancel", "148", "--yes")
	for _, id := range []int64{1, 2} {
		task, err := db.Task(ctx, id, 148)
		if err != nil || task.Cancelled != (id == 1) || task.Paused {
			t.Fatal(task, err)
		}
	}
}

func TestTaskURL(t *testing.T) {
	target := store.TaskTarget{TaskStatus: store.TaskStatus{Issue: 148, PullRequest: 33, Host: "github.com", Repository: "alex/demo", Title: "https://evil.example/"}}
	check := func(want string) {
		t.Helper()
		if got := taskURL(target); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	check("https://github.com/alex/demo/pull/33")
	target.Repository = "alex/../evil"
	check("")
	target.GitLab, target.Host, target.Repository = true, "https://gitlab.example:8443", "team/sub/demo"
	check("https://gitlab.example:8443/team/sub/demo/-/merge_requests/33")
	target.PullRequest = 0
	check("https://gitlab.example:8443/team/sub/demo/-/issues/148")
	target.Host = "http://gitlab.example"
	check("")
	target.AllowHTTP = true
	check("http://gitlab.example/team/sub/demo/-/issues/148")
	target.Host = "http://gitlab.example@evil.example"
	check("")
}

func TestTaskRetryEvidence(t *testing.T) {
	s := store.TaskStatus{Issue: 148, Phase: "Blocked", Status: "blocked", Reason: store.StartupSession, Role: "Coder", Version: 4, RunID: 7, Revision: strings.Repeat("a", 40)}
	r, ok := startupRetry(s)
	if !ok || !r.Coding || r.Run != 7 || r.Version != 4 || r.SHA != s.Revision {
		t.Fatal(r)
	}
	s.Reason = store.StartupFetch
	if _, ok := startupRetry(s); ok {
		t.Fatal("missing fetch evidence")
	}
	s.FetchCategory = "transport"
	if r, ok := startupRetry(s); !ok || !r.Coding || r.SHA != s.Revision {
		t.Fatal(r)
	}
	s.Reason, s.FetchCategory = store.StartupSession, ""
	s.PullRequest, s.Role = 1, "Reviewer"
	if _, ok := startupRetry(s); ok {
		t.Fatal("missing head")
	}
	s.HeadSHA = s.Revision
	if r, ok := startupRetry(s); !ok || r.Coding || r.Repair {
		t.Fatal(r)
	}
	s.Role, s.RetryRepair = "Coder", true
	if r, ok := startupRetry(s); !ok || !r.Repair {
		t.Fatal(r)
	}
	s.Paused = true
	if _, ok := startupRetry(s); ok {
		t.Fatal("paused")
	}
}

func TestRetryRequiresCurrentSnapshotAndLock(t *testing.T) {
	ctx := t.Context()
	home := logTestHome(t)
	t.Setenv("BATONIC_HOME", home)
	root, _, err := checkoutRoot(ctx, testCheckout(t))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	id, err := db.Register(ctx, offlineProject(root))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetEnabled(ctx, root, true); err != nil {
		t.Fatal(err)
	}
	task, _, err := db.Claim(ctx, id, 148)
	if err != nil {
		t.Fatal(err)
	}
	task, err = db.Begin(ctx, task, "codex", t.TempDir(), strings.Repeat("a", 40), "main")
	if err != nil {
		t.Fatal(err)
	}
	task, err = db.Finish(ctx, task, store.Outcome{Reason: store.StartupLaunch})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.ReadTaskTarget(ctx, home, root, 148)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := acquirePollingLock()
	if err != nil {
		t.Fatal(err)
	}
	var diag strings.Builder
	err = Execute(ctx, []string{"task", "retry", "148", "--project", root}, "test", io.Discard, &diag)
	if err == nil || !strings.Contains(diag.String(), "Live retry is unavailable") {
		t.Fatal(err, diag.String())
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.SetControls(ctx, task, true, false); err != nil {
		t.Fatal(err)
	}
	cmd := taskCommand(nil, nil)
	cmd.SetContext(ctx)
	if err := retryTask(cmd, home, root, snapshot); err == nil || !strings.Contains(err.Error(), "Task changed") {
		t.Fatal(err)
	}
}
