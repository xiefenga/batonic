package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

type taskPeer struct {
	probe func() bool
	sent  []ipc.Control
	err   error
}

func (p *taskPeer) CanRetry(context.Context, string, ipc.Control) bool { return false }
func (p *taskPeer) Retry(ctx context.Context, home string, c ipc.Control) (ipc.RetryResult, error) {
	return ipc.RetryResult{}, p.Apply(ctx, home, c)
}
func (p *taskPeer) SupportsMessages(context.Context, string) bool { return false }
func (p *taskPeer) SupportsControls(context.Context, string) bool { return p.probe() }
func (p *taskPeer) Apply(_ context.Context, _ string, c ipc.Control) error {
	p.sent = append(p.sent, c)
	return p.err
}

func TestIssueCommands(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BATONIC_HOME", home)
	db, err := store.Open(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	register := func(repo string, id int64) string {
		t.Helper()
		root, _, e := checkoutRoot(t.Context(), testCheckout(t))
		if e != nil {
			t.Fatal(e)
		}
		p := offlineProject(root)
		p.Repository, p.RepositoryID = repo, id
		pid, e := db.Register(t.Context(), p)
		if e != nil {
			t.Fatal(e)
		}
		if _, _, e = db.Claim(t.Context(), pid, 148); e != nil {
			t.Fatal(e)
		}
		return root
	}
	first := register("alex/one", 1)
	second := register("alex/two", 2)
	sub := filepath.Join(first, "sub")
	if err = os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	peer := &taskPeer{}
	var opened string
	run := func(ok bool, args ...string) string {
		t.Helper()
		var out strings.Builder
		cmd := taskCommands(peer, func(_ context.Context, url string) error { opened = url; return nil })
		cmd.SetIn(strings.NewReader("y\n"))
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		e := cmd.ExecuteContext(t.Context())
		if (e == nil) != ok {
			t.Fatalf("%v: %v %s", args, e, out.String())
		}
		if e != nil {
			return e.Error()
		}
		return out.String()
	}
	got := run(true, "show", "148")
	for _, want := range []string{"alex/one #148", "Phase:", "Next:", "Reason:", "open, pause, cancel"} {
		if !strings.Contains(got, want) || strings.Contains(got, "alex/two") {
			t.Fatal(got)
		}
	}
	run(true, "open", "148", "--project", second)
	if opened != "https://github.com/alex/two/issues/148" {
		t.Fatal(opened)
	}
	run(false, "pause", "148", "--project", testCheckout(t))
	run(false, "pause", "148", "--project", "")
	run(false, "pause", "149")
	run(false, "cancel", "148")
	run(false, "retry", "148")
	run(true, "pause", "148")
	run(false, "resume", "148")
	if got := run(true, "show", "148"); !strings.Contains(got, "Controls: open, cancel") {
		t.Fatal(got)
	}
	lock, err := acquirePollingLock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	peer.probe = func() bool { return false }
	run(false, "cancel", "148", "--yes")
	if got := run(true, "show", "148"); !strings.Contains(got, "Controls: open\n") {
		t.Fatal(got)
	}
	peer.probe = func() bool {
		task, e := db.Task(t.Context(), 2, 148)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = db.SetControls(t.Context(), task, true, false); e != nil {
			t.Fatal(e)
		}
		return true
	}
	if got := run(false, "pause", "148", "--project", second); !strings.Contains(got, "Stale") {
		t.Fatal(got)
	}
	if len(peer.sent) != 0 {
		t.Fatal(peer.sent)
	}
	peer.probe = func() bool { return true }
	peer.err = context.DeadlineExceeded
	if got := run(false, "cancel", "148", "--yes"); !strings.Contains(got, "Unknown outcome") {
		t.Fatal(got)
	}
	if len(peer.sent) != 1 || peer.sent[0] != (ipc.Control{Project: 1, Task: 1, Issue: 148, Version: 2, Action: "cancel"}) {
		t.Fatal(peer.sent)
	}
	if err = db.SetEnabled(t.Context(), first, true); err != nil {
		t.Fatal(err)
	}
	if got := run(false, "retry", "148"); !strings.Contains(got, "Retry unavailable") {
		t.Fatal(got)
	}
	task, err := db.Task(t.Context(), 1, 148)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.SetControls(t.Context(), task, false, false); err != nil {
		t.Fatal(err)
	}
	if got := run(false, "retry", "148"); !strings.Contains(got, "Retry not confirmed") || !strings.Contains(got, "1.148.1.3") {
		t.Fatal(got)
	}
	if len(peer.sent) != 2 || peer.sent[1] != (ipc.Control{Action: "retry", Project: 1, Issue: 148, Task: 1, Version: 3}) {
		t.Fatal(peer.sent)
	}
	if err = lock.Close(); err != nil {
		t.Fatal(err)
	}
	run(true, "cancel", "148", "--yes")
	for id := int64(1); id <= 2; id++ {
		task, e := db.Task(t.Context(), id, 148)
		if e != nil || task.Cancelled != (id == 1) {
			t.Fatal(id, e)
		}
	}
}

func TestTaskRetryEvidence(t *testing.T) {
	task := store.TaskStatus{Issue: 148, Version: 4, RunID: 7, Revision: strings.Repeat("a", 40), Role: "Coder", Status: "blocked", Phase: "Blocked", Reason: store.StartupLaunch}
	for _, role := range []string{"Coder", "Reviewer", "Repair"} {
		task.PullRequest = 0
		task.Role = role
		if role != "Coder" {
			task.PullRequest = 3
			task.HeadSHA = task.Revision
		}
		if role == "Repair" {
			task.Role = "Coder"
			task.RetryRepair = true
		}
		r, ok := taskRetry(task, true)
		if !ok || r.Run != 7 || r.Version != 4 || r.SHA != task.Revision || r.Coding != (role == "Coder") || r.Repair != (role == "Repair") {
			t.Fatalf("%s %+v", role, r)
		}
	}
	if _, ok := taskRetry(task, false); ok {
		t.Fatal("disabled project")
	}
	task.HeadSHA = strings.Repeat("b", 40)
	if _, ok := taskRetry(task, true); ok {
		t.Fatal("changed head")
	}
	task.HeadSHA = "short"
	task.Revision = "short"
	if _, ok := taskRetry(task, true); ok {
		t.Fatal("invalid revision")
	}
}

func TestPermanentCancellation(t *testing.T) {
	u := controlSnapshot()
	actions := u.controlsFor(u.data.Tasks[0])
	a := actions[len(actions)-1]
	for _, key := range []rune{'y', 'n', 3, 27, 0} {
		s := &testScreen{key: key, fail: key == 0}
		if confirmCancellation(t.Context(), s, a) != (key == 'y') || !s.restored || !strings.Contains(s.String(), "Permanently cancel") || !strings.Contains(s.String(), "#148") {
			t.Fatalf("key %d: %s", key, s.String())
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := &testScreen{key: 'y'}
	if confirmCancellation(ctx, s, a) || !s.restored {
		t.Fatal("cancelled prompt accepted or terminal not restored")
	}
}

func TestOfflineFetchRetryDeadline(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	t.Setenv("BATONIC_HOME", home)
	dir := testCheckout(t)
	root, _, err := checkoutRoot(ctx, dir)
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
	if err = db.SetEnabled(ctx, root, true); err != nil {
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
	now := time.Now()
	due := now.Add(2 * time.Hour).UnixMilli()
	task, err = db.Finish(ctx, task, store.Outcome{Reason: store.StartupFetch, FetchCategory: "transport", FetchDue: due})
	if err != nil {
		t.Fatal(err)
	}
	for i, deadline := range []time.Time{now.Add(time.Hour), now.Add(-time.Hour)} {
		task, err = db.UpdateFetchRetry(ctx, task, i+1, due, deadline.UnixNano())
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		if err := Execute(ctx, []string{"task", "show", "148", "--project", dir}, "dev", &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		controls := strings.SplitAfter(out.String(), "Controls: ")
		if len(controls) != 2 || strings.Contains(controls[1], "retry") != (i == 1) {
			t.Errorf("provider deadline %v: %s", deadline, out.String())
		}
	}
}

func TestResumeWithoutRepairOffer(t *testing.T) {
	ctx := t.Context()
	home, db, p, task := mergeCommandFixture(t)
	if err := db.SetEnabled(ctx, p.Path, true); err != nil {
		t.Fatal(err)
	}
	task, err := db.OfferRepair(ctx, task, "", "pending")
	if err != nil {
		t.Fatal(err)
	}
	task, err = db.SetControls(ctx, task, true, false)
	if err != nil {
		t.Fatal(err)
	}
	data, err := store.ReadDashboard(ctx, home, 42)
	if err != nil || len(data.Tasks) != 1 || data.Tasks[0].CanGrant {
		t.Fatal(data, err)
	}
	want := ipc.Control{Action: "resume", Project: task.ProjectID, Issue: 42, Task: task.ID, Version: task.Version}
	t.Run("dashboard", func(t *testing.T) {
		u := controlSnapshot()
		u.data = data
		d := dashboard{}
		d.apply(u)
		d.frame(110, 30)
		d.key('g')
		if d.confirm != nil || d.request != nil {
			t.Fatal("grant available without offer")
		}
		d.key('p')
		if d.confirm == nil || d.confirm.control != want {
			t.Fatal(d.actionKeys())
		}
		d.frame(110, 30)
		d.key('y')
		if d.request == nil || d.request.control != want {
			t.Fatal(d.request)
		}
	})
	t.Run("status", func(t *testing.T) {
		got := formatStatus(data.Tasks, false, 42)
		if !strings.Contains(got, "batonic task resume ") || strings.Contains(got, "Manual recovery") || strings.Contains(got, "grant-repair") {
			t.Fatal(got)
		}
	})
	t.Run("issue", func(t *testing.T) {
		peer := &taskPeer{probe: func() bool { return true }}
		cmd := taskCommands(peer, nil)
		cmd.SetArgs([]string{"resume", "42", "--live", "--project", p.Path})
		cmd.SetOut(io.Discard)
		if err := cmd.ExecuteContext(t.Context()); err != nil || len(peer.sent) != 1 || peer.sent[0] != want {
			t.Fatal(err, peer.sent)
		}
	})
}
