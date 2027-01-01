package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func controlSnapshot() update {
	u := overview()
	u.controls = true
	u.at = time.Now()
	u.data.Projects[0].Repository = "org/repo"
	u.data.Projects[0].Enabled = true
	task := &u.data.Tasks[0]
	task.Repository = "org/repo"
	task.Version = 12
	task.Issue = 148
	task.Phase, task.Status, task.Reason = "Blocked", "blocked", "review_missing"
	return u
}

func TestDashboardMissingReview(t *testing.T) {
	d := dashboard{theme: theme{ascii: true, reduced: true}}
	u := controlSnapshot()
	d.apply(u)
	for _, k := range []rune{0, '?', 27, '\r'} {
		d.key(k)
		frame := d.frame(100, 32)
		for _, key := range []string{"o Open PR", "p Pause", "x Cancel"} {
			if !strings.Contains(frame, key) {
				t.Fatal(frame)
			}
		}
		if strings.Contains(frame, "r Retry") || strings.Contains(frame, "m Message") || d.moving {
			t.Fatal(frame)
		}
	}
	if !strings.Contains(d.frame(100, 32), "formal verdict") {
		t.Fatal("lost missing evidence guidance")
	}
	d.key('x')
	d.key('x')
	d.key('\r')
	if d.request != nil {
		t.Fatal("duplicate cancellation")
	}
	frame := d.frame(80, 20)
	for _, value := range []string{"P1 github.com/org/repo #148", "Task 1 v12", "Reviewer", "af2dfe62", "review_missing", "Permanently", "y Yes"} {
		if !strings.Contains(frame, value) {
			t.Fatal(frame)
		}
	}
	d.key(27)
	if d.confirm != nil || d.request != nil {
		t.Fatal("escape submitted")
	}
	d.key('x')
	d.frame(20, 8)
	d.key('y')
	if d.request != nil {
		t.Fatal("confirmed hidden effect")
	}
	for range 40 {
		d.key('j')
		d.frame(20, 8)
	}
	d.key('y')
	if d.request == nil || d.request.control.Action != "cancel" {
		t.Fatal("missing confirmed cancellation")
	}
}

func TestDashboardControlSafety(t *testing.T) {
	for _, mode := range []string{"old", "offline", "stale", "frozen", "resuming", "mismatch", "busy", "removed", "changed"} {
		t.Run(mode, func(t *testing.T) {
			u := controlSnapshot()
			d := dashboard{}
			d.apply(u)
			d.frame(80, 20)
			d.key('p')
			switch mode {
			case "old":
				u.controls = false
			case "offline":
				u.online = false
			case "stale":
				u.failed = true
			case "frozen":
				d.frozen = true
			case "resuming":
			case "busy":
				d.busy = true
			case "mismatch":
				u.data.Projects[0].Host = "another"
			case "removed":
				u.data.Tasks = u.data.Tasks[1:]
			case "changed":
				u.data.Tasks[0].Version++
			}
			d.apply(u)
			d.resuming = mode == "resuming"
			d.frame(80, 20)
			d.key('y')
			if d.confirm != nil || d.request != nil || !strings.Contains(d.notice, "Stale") {
				t.Fatal("stale prompt retained", d.notice)
			}
		})
	}
}

func TestDashboardControlBinding(t *testing.T) {
	u := controlSnapshot()
	// Task 1 sorts first while it is the only task needing input.
	u.data.Tasks[0], u.data.Tasks[1] = u.data.Tasks[1], u.data.Tasks[0]
	d := dashboard{}
	d.apply(u)
	d.frame(80, 20)
	d.key('p')
	// Task 2 joins the same group ahead of task 1 during confirmation.
	other := &u.data.Tasks[0]
	other.Phase, other.Status, other.Reason = "Blocked", "blocked", "turn_limit"
	d.apply(u)
	d.frame(80, 20)
	d.key('y')
	if d.request == nil || d.request.control.Task != 1 || d.views[0].index != 1 {
		t.Fatal("selection changed")
	}
	a := *d.request
	for _, tc := range []struct {
		err  error
		want string
	}{{nil, "Completed"}, {ipc.ErrRefused, "Refused"}, {errors.New("private"), "Unknown"}} {
		calls := 0
		apply := func(_ context.Context, home string, c ipc.Control) error {
			calls++
			if home != "home" || c != a.control {
				t.Fatal(c)
			}
			return tc.err
		}
		got := a.submit(t.Context(), "home", func(context.Context) update { return u }, apply)
		if calls != 1 || !strings.HasPrefix(got, tc.want) || strings.Contains(got, "private") {
			t.Fatal(got, calls)
		}
	}
	u.data.Tasks[1].HeadSHA = "changed"
	if got := a.submit(t.Context(), "home", func(context.Context) update { return u }, nil); !strings.HasPrefix(got, "Stale") {
		t.Fatal(got)
	}
	d.request = nil
	for _, k := range "/pxrmq" {
		d.key(k)
		d.frame(35, 9)
	}
	if d.views[0].filter != "pxrmq" || d.confirm != nil || d.request != nil {
		t.Fatal("shortcut escaped filter")
	}
}

func TestTaskLinksAndResume(t *testing.T) {
	u := controlSnapshot()
	task := u.data.Tasks[0]
	task.Paused = true
	for _, reason := range []string{"termination_unconfirmed", "review_missing"} {
		task.Reason = reason
		if got := u.controlsFor(task); len(got) != 1 || got[0].key != 'x' {
			t.Fatal(reason, got)
		}
	}
	for _, reason := range []string{"repair_limit", "interrupted"} {
		task.Reason = reason
		if got := u.controlsFor(task); len(got) != 2 || got[0].control.Action != "resume" || got[1].key != 'x' {
			t.Fatal(reason, got)
		}
	}
	task.PullRequest = 0
	if link, _ := taskLink(task); link != "https://github.com/org/repo/issues/148" {
		t.Fatal(link)
	}
	task.GitLab, task.Host, task.PullRequest = true, "https://gitlab.example", 42
	if link, _ := taskLink(task); link != "https://gitlab.example/org/repo/-/merge_requests/42" {
		t.Fatal(link)
	}
	task.Repository = "../unsafe"
	if link, _ := taskLink(task); link != "" {
		t.Fatal(link)
	}
}

// Hold the submit read until shutdown. Navigation and quit must still work.
type controlScreen struct {
	testScreen
	step int
}

func (s *controlScreen) read(ms int) (rune, error) {
	time.Sleep(time.Duration(ms) * time.Millisecond)
	if s.step == 0 && !strings.Contains(s.String(), "x Cancel") {
		return 0, nil
	}
	s.step++
	switch s.step {
	case 1:
		return 'x', nil
	case 2, 3:
		return 'y', nil
	case 4:
		return '2', nil
	default:
		return 'q', nil
	}
}

func TestDashboardPendingControl(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &controlScreen{}
		reads := 0
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := runDashboard(ctx, s, dashboard{}, func(ctx context.Context) update {
			reads++
			if reads == 1 {
				return controlSnapshot()
			}
			<-ctx.Done()
			return update{failed: true}
		})
		if err != nil || reads != 2 || !s.restored || !strings.Contains(s.String(), "Queued locally: Cancel") || !strings.Contains(s.String(), "Polling       ID") {
			t.Fatalf("reads %d, err %v, screen %q", reads, err, s.String())
		}
	})
}

func TestNoticePreservesSnapshotHealth(t *testing.T) {
	d := dashboard{theme: theme{ascii: true}}
	u := controlSnapshot()
	d.apply(u)
	d.notice = "Open request completed"
	for _, step := range []struct {
		sample update
		health string
	}{
		{u, "Live"},
		{update{failed: true}, "Stale"},
		{update{at: u.at, data: u.data}, "Offline"},
	} {
		d.apply(step.sample)
		for _, width := range []int{20, 80} {
			banner := d.lines(width, 12)[0]
			if !strings.Contains(banner, step.health) || !strings.Contains(banner, "Open") || len(d.rows) == 0 {
				t.Fatalf("want %s alongside feedback, got %q", step.health, banner)
			}
		}
	}
}

func TestPausedFetchControls(t *testing.T) {
	u := controlSnapshot()
	task := &u.data.Tasks[0]
	task.Role, task.PullRequest, task.Reason, task.Paused = "Coder", 0, store.StartupFetch, true
	for _, tc := range []struct {
		category string
		resume   bool
	}{
		{"", false}, {"transport", true},
	} {
		task.FetchCategory = tc.category
		snapshot := formatStatus(u.data.Tasks, false, task.Issue)
		controls := u.controlsFor(*task)
		if strings.Contains(snapshot, "batonic task resume ") != tc.resume || (len(controls) == 2 && controls[0].control.Action == "resume") != tc.resume {
			t.Fatalf("fetch category %q: controls %v, snapshot %s", tc.category, controls, snapshot)
		}
	}
}
