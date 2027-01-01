package cli

import (
	"bytes"
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

type confirmationScreen struct {
	testScreen
	buffered bool
}

func (s *confirmationScreen) pendingInput() (bool, error) {
	return s.buffered, nil
}

func TestMergeConfirmationKeys(t *testing.T) {
	for _, k := range []rune{27, 'n', '\r', 'Y', 'y', 3} {
		screen := &confirmationScreen{testScreen: testScreen{key: k}}
		yes, err := askMerge(t.Context(), screen, "Preview")
		if err != nil || yes != (k == 'y') || !screen.restored || !strings.Contains(screen.String(), "Esc cancel") {
			t.Fatalf("key %q: %v %v", k, yes, err)
		}
	}
}

func TestMergeResolution(t *testing.T) {
	task := store.TaskStatus{ID: 1, ProjectID: 1, Issue: 42, Host: "github.com", Repository: "org/repo", PullRequest: 7}
	m, link, err := uniqueChange([]store.TaskStatus{task})
	if err != nil || !m.Unique || link != "https://github.com/org/repo/pull/7" {
		t.Fatal(m, link, err)
	}
	other := task
	other.ProjectID = 2
	if _, _, err = uniqueChange([]store.TaskStatus{task, other}); err == nil {
		t.Fatal("ambiguous issue accepted")
	}
	for state, want := range map[string]string{"waiting": "Waiting", "pending": "Merging", "queued": "Queued", "uncertain": "uncertain", "merged": "Merged", "refused": "Refused", "rejected": "Refused"} {
		if msg := mergeOutcome(ipc.MergeResult{State: state}, nil, true); !strings.Contains(msg, want) {
			t.Fatal(msg)
		}
	}
}

func TestDashboardMerge(t *testing.T) {
	for _, scenario := range []string{"manual", "offline", "cancel pending", "escape", "head", "target", "version", "selection", "stale", "disabled", "refusal", "confirm"} {
		t.Run(scenario, func(t *testing.T) {
			u := controlSnapshot()
			u.data.Tasks = u.data.Tasks[:1]
			task := &u.data.Tasks[0]
			task.Phase, task.Target, task.HeadSHA, task.Status = "AwaitingMerge", "main", strings.Repeat("b", 40), "verified"
			u.mergeEnabled = map[int64]bool{1: scenario != "manual"}
			u.online = scenario != "offline"
			d := dashboard{theme: theme{ascii: true, reduced: true}}
			d.apply(u)
			d.frame(110, 30)
			d.key('m')
			if scenario == "manual" || scenario == "offline" {
				if d.request != nil || d.confirm != nil {
					t.Fatal("offered merge")
				}
				return
			}
			if d.request == nil || d.request.preview.Ticket != "" {
				t.Fatal("expected read-only preview")
			}
			d.busy, d.preview, d.request = true, d.request, nil
			if scenario == "cancel pending" {
				d.key(27)
			}
			r := ipc.MergeResult{State: "ready", Ticket: "ticket", Checks: "Required checks passed", Method: "squash", Queue: true}
			if scenario == "refusal" {
				r = ipc.MergeResult{State: "refused", Reason: "Check Merger permission"}
			}
			d.finishPreview(r)
			if scenario == "refusal" || scenario == "cancel pending" {
				if d.confirm != nil || d.request != nil || scenario == "refusal" && !strings.Contains(d.notice, "Merger") {
					t.Fatal("unexpected confirmation", d.notice)
				}
				return
			}
			d.key('y')
			if d.request != nil {
				t.Fatal("confirmed before preview rendered")
			}
			frame := d.frame(110, 30)
			for _, want := range []string{"P1 github.com/org/repo", "https://github.com/org/repo/pull/118", task.HeadSHA, "Target main", "squash", "Required checks passed", "Enqueue", "Esc"} {
				if !strings.Contains(frame, want) {
					t.Fatalf("missing %s in %s", want, frame)
				}
			}
			switch scenario {
			case "escape":
				d.key(27)
			case "head":
				task.HeadSHA = strings.Repeat("c", 40)
			case "target":
				task.Target = "release"
			case "version":
				task.Version++
			case "selection":
				task.ID++
			case "stale":
				u.failed = true
			case "disabled":
				u.mergeEnabled[1] = false
			}
			u.at = time.Now()
			d.apply(u)
			d.frame(110, 30)
			d.key('y')
			if scenario == "confirm" {
				if d.request == nil || d.request.preview.Ticket != "ticket" {
					t.Fatal("lost confirmation")
				}
				d.request = nil
				d.key('y')
			}
			if d.confirm != nil || d.request != nil {
				t.Fatal("unexpected submission")
			}
		})
	}
}

func mergeCommandFixture(t *testing.T) (string, *store.Store, store.Project, store.Task) {
	t.Helper()
	ctx, home := t.Context(), t.TempDir()
	t.Setenv("BATONIC_HOME", home)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(ctx, home)
	check(err)
	t.Cleanup(func() { _ = db.Close() })
	root, _, err := checkoutRoot(ctx, testCheckout(t))
	check(err)
	p := offlineProject(root)
	id, err := db.Register(ctx, p)
	check(err)
	task, _, err := db.Claim(ctx, id, 42)
	check(err)
	must := func(task store.Task, err error) store.Task { t.Helper(); check(err); return task }
	task = must(db.Begin(ctx, task, "codex", t.TempDir(), strings.Repeat("a", 40), "main"))
	task = must(db.SaveSession(ctx, task, "coder", nil))
	task = must(db.StartTurn(ctx, task))
	task = must(db.Finish(ctx, task, store.Outcome{PullRequest: 7, Branch: "topic", HeadSHA: strings.Repeat("b", 40)}))
	task = must(db.Transition(ctx, task, "AwaitingMerge", "", "open"))
	return home, db, p, task
}

func TestMergeCommandRequiresInteractiveConfirmation(t *testing.T) {
	ctx := t.Context()
	home, db, p, task := mergeCommandFixture(t)
	id := task.ProjectID
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"task", "auto-merge", "42"}, {"task", "auto-merge", "42", "--off"}} {
		var out, diag bytes.Buffer
		if err := Execute(ctx, args, "test", &out, &diag); err == nil || out.Len() != 0 || !strings.Contains(diag.String(), "interactive") {
			t.Fatal(args, err, out.String(), diag.String())
		}
		if _, revision, err := db.AutoMergeConsent(ctx, task); err != nil || revision != 0 {
			t.Fatal(revision, err)
		}
	}
	for _, mode := range []string{"manual", "confirm"} {
		check(os.WriteFile(filepath.Join(home, "config.yaml"), []byte("merge: {mode: "+mode+"}"), 0600))
		var out, diag bytes.Buffer
		err := Execute(ctx, []string{"task", "merge", "42"}, "test", &out, &diag)
		want := "Merge manually"
		if mode == "confirm" {
			want = "interactive"
		}
		if err == nil || out.Len() != 0 || !strings.Contains(diag.String(), want) || !strings.Contains(diag.String(), "https://github.com/"+p.Repository+"/pull/7") {
			t.Fatal(mode, err, out.String(), diag.String())
		}
		current, err := db.Task(ctx, id, 42)
		check(err)
		if current.Version != task.Version {
			t.Fatal("changed task without confirmation")
		}
	}
}

type mergeCancellationScreen struct {
	testScreen
	started chan struct{}
	step    int
}

func (s *mergeCancellationScreen) read(ms int) (rune, error) {
	time.Sleep(time.Duration(ms) * time.Millisecond)
	switch s.step {
	case 0:
		if strings.Contains(s.String(), "m Merge") {
			s.step++
			return 'm', nil
		}
	case 1:
		select {
		case <-s.started:
			s.step++
			s.Reset()
			return 27, nil
		default:
		}
	case 2:
		if strings.Contains(s.String(), "m Merge") {
			s.step++
			return 'q', nil
		}
	}
	return 0, nil
}

func TestCancelMergeRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	old := controlEndpoint
	controlEndpoint = ipc.Isolated(rand.Uint64())
	defer func() { controlEndpoint = old }()
	server, err := controlEndpoint.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	screen := &mergeCancellationScreen{started: make(chan struct{})}
	server.SetMerge("home", func(ctx context.Context, _ ipc.MergeTarget) (ipc.MergeResult, ipc.MergeSubmit) {
		close(screen.started)
		<-ctx.Done()
		return ipc.MergeResult{State: "refused", Reason: "cancelled"}, nil
	})
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, cancel, nil, 1) }()
	err = runDashboard(ctx, screen, dashboard{home: "home", theme: theme{ascii: true}}, func(context.Context) update {
		u := controlSnapshot()
		u.mergeEnabled = map[int64]bool{1: true}
		u.data.Tasks = u.data.Tasks[:1]
		u.data.Tasks[0].Phase = "AwaitingMerge"
		u.data.Tasks[0].Target = "main"
		return u
	})
	cancel()
	if serverErr := <-done; serverErr != nil || err != nil || screen.step != 3 {
		t.Fatal(serverErr, err, screen.step, screen.String())
	}
}

func TestOutstandingMergeActions(t *testing.T) {
	u := controlSnapshot()
	u.mergeEnabled = map[int64]bool{1: true}
	task := u.data.Tasks[0]
	task.Phase = "AwaitingMerge"
	task.Target = "main"
	for state, want := range map[string]string{"waiting": "Waiting", "pending": "Merging", "queued": "Queued", "merged": "Merged", "rejected": "Rejected", "withdrawn": "", "withdrawal unconfirmed": "Unconfirmed", "already merged": "Merged"} {
		task.MergeState = state
		d := dashboard{}
		if label := d.phase(task).label; want != "" && label != want {
			t.Fatalf("state %s: %s", state, label)
		}
		offered := false
		for _, a := range u.controlsFor(task) {
			offered = offered || a.key == 'm'
		}
		if offered != (state == "rejected" || state == "withdrawn") {
			t.Fatalf("offered merge for %s: %t", state, offered)
		}
	}
}

func TestMergeInputDuringDelayedPreview(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	endpoint := ipc.Isolated(rand.Uint64())
	server, err := endpoint.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	server.SetMerge("home", func(ctx context.Context, _ ipc.MergeTarget) (ipc.MergeResult, ipc.MergeSubmit) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return ipc.MergeResult{State: "uncertain"}, nil
		}
		return ipc.MergeResult{State: "ready", Method: "squash", Checks: "passed"}, func(context.Context) ipc.MergeResult {
			t.Error("submitted buffered input")
			return ipc.MergeResult{State: "queued"}
		}
	})
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, cancel, nil, 1) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	screen := &confirmationScreen{}
	go func() {
		select {
		case <-started:
			screen.key = 'y'
			screen.buffered = true
			close(release)
		case <-ctx.Done():
		}
	}()
	m := ipc.MergeTarget{Project: 1, Task: 3, Issue: 42, Version: 1, Change: 7, Host: "github.com", Repository: "org/repo", Head: "abc", Target: "main"}
	r, err := endpoint.Merge(ctx, "home", m, "")
	if err != nil || r.State != "ready" {
		t.Fatal(r, err)
	}
	<-release
	yes, err := askMerge(ctx, screen, mergePrompt(m, "https://github.com/org/repo/pull/7", r))
	if err != nil || yes || !screen.restored || !strings.Contains(screen.String(), "Source SHA abc") {
		t.Fatal("buffered confirmation", yes, err, screen.String())
	}
}

type bufferedDashboard struct {
	testScreen
	height        int
	checked, sent bool
}

func (s *bufferedDashboard) size() (int, int, error) { return 110, s.height, nil }

func (s *bufferedDashboard) pendingInput() (bool, error) {
	s.checked = strings.Contains(s.String(), "Merge this revision once?")
	return true, nil
}

func (s *bufferedDashboard) read(int) (rune, error) {
	if s.sent {
		return 'q', nil
	}
	if !strings.Contains(s.String(), "Merge this revision once?") {
		return 'j', nil
	}
	s.sent = true
	return 'y', nil
}

func TestDashboardBufferedMerge(t *testing.T) {
	for _, height := range []int{10, 30} {
		u := controlSnapshot()
		u.data.Tasks = u.data.Tasks[:1]
		u.data.Tasks[0].Phase = "AwaitingMerge"
		u.data.Tasks[0].Target = "main"
		u.mergeEnabled = map[int64]bool{1: true}
		d := dashboard{theme: theme{ascii: true}}
		d.apply(u)
		d.frame(110, height)
		d.key('m')
		d.preview, d.request = d.request, nil
		d.finishPreview(ipc.MergeResult{State: "ready", Ticket: "ticket", Checks: "passed", Method: "squash"})
		if d.confirm == nil {
			t.Fatal("no preview")
		}
		screen := &bufferedDashboard{height: height}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		err := runDashboard(ctx, screen, d, func(context.Context) update { return u })
		cancel()
		if err != nil || !screen.checked || !screen.sent || !strings.Contains(screen.String(), "merge cancelled") || strings.Contains(screen.String(), "Submitting confirmed merge") {
			t.Fatal(height, err, screen.String())
		}
	}
}
