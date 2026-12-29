package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xiefenga/batonic/internal/store"
)

func TestStatusMode(t *testing.T) {
	var buf bytes.Buffer
	for _, once := range []bool{false, true} {
		if _, ok := statusTerminal(&buf, os.Stdout, once); ok {
			t.Fatal("redirected input")
		}
		if _, ok := statusTerminal(os.Stdin, &buf, once); ok {
			t.Fatal("redirected output")
		}
	}
	if _, ok := statusTerminal(os.Stdin, os.Stdout, true); ok {
		t.Fatal("--once")
	}
}

func TestDashboardRefresh(t *testing.T) {
	d := dashboard{}
	u := update{online: true, at: time.Unix(90, 0)}
	u.data.Tasks = []store.TaskStatus{
		{ID: 1, Issue: 1, Phase: "Coding", Status: "running", StartedAt: 30, Repository: "one"},
		{ID: 2, Issue: 2, Phase: "Pending", Repository: "two"},
		{ID: 3, Issue: 3, Phase: "Blocked", Repository: "three", Reason: "permission", Workspace: "work\x1b]8;\a", CoderSession: "abc"},
		{ID: 4, Issue: 4, Phase: "Done", Repository: "four"},
	}
	u.data.Projects = []store.ProjectStatus{{ID: 9, Enabled: true, Repository: "three"}}
	u.data.Runs = []store.RunStatus{{ID: 10, Status: "verified", StartedAt: 10, EndedAt: 12}}
	d.apply(u)
	check := func(keys, want string) {
		t.Helper()
		for _, k := range keys {
			d.key(k)
			d.frame(110, 7)
		}
		frame := d.frame(110, 7)
		if !strings.Contains(frame, want) || strings.Contains(frame, "\x1b]") {
			t.Fatalf("%q missing %q in %q", keys, want, frame)
		}
	}
	check("", "3 tasks  * 1 running  ! 1 blocked")
	check("", "1m0s")
	check("jj", "> !Blocked")
	if d.views[0].top != 1 {
		t.Fatal("scroll")
	}
	d.apply(u)
	check("", "three")
	if d.views[0].top != 1 {
		t.Fatal("lost scroll")
	}
	check(" ", "FROZEN")
	d.apply(update{})
	check(" ", "ONLINE")
	d.apply(update{failed: true})
	check("", "STALE | OFFLINE")
	check("", "three")
	u.data.Tasks = u.data.Tasks[1:]
	d.apply(u)
	check("", "ONLINE")
	check("", "> !Blocked")
	check("\r", "permission")
	if got := d.frame(80, 22); !strings.Contains(got, "abc") || strings.Contains(got, "\x1b]") {
		t.Fatal(got)
	}
	u.data.Tasks = u.data.Tasks[1:1]
	d.apply(u)
	check("", "No matches")
	if d.detail {
		t.Fatal("disappeared detail")
	}
	check("2", "enabled")
	check("3", "verified")
	check("?", "Help")
	check("\x1b1", "No matches")
	u.data.Tasks = append(u.data.Tasks, store.TaskStatus{ID: 8, Phase: "Done", Repository: "four"})
	d.apply(u)
	check("a", "four")
	check("/missing\r", "No matches")
	check("\x1b", "four")
	for _, size := range []int{0, 1, 6, 20, 60} {
		d.frame(size, size)
	}
}

type testScreen struct {
	strings.Builder
	key            rune
	fail, restored bool
}

func (s *testScreen) enter() (func() error, error) {
	return func() error { s.restored = true; return nil }, nil
}
func (s *testScreen) size() (int, int, error) { return 80, 24, nil }
func (s *testScreen) write(v string) error    { _, err := s.WriteString(v); return err }
func (s *testScreen) read() (rune, error) {
	if s.fail {
		return 0, errors.New("read")
	}
	return s.key, nil
}

func TestDashboardCleanup(t *testing.T) {
	for _, k := range []rune{'q', 3, 0} {
		s := &testScreen{key: k, fail: k == 0}
		joined := make(chan struct{})
		err := runDashboard(t.Context(), s, dashboard{}, func(ctx context.Context) update {
			<-ctx.Done()
			close(joined)
			return update{}
		})
		if (err != nil) != s.fail || !s.restored || !strings.HasSuffix(s.String(), "\x1b[?25h\x1b[?1049l") {
			t.Fatalf("%q %v", s.String(), err)
		}
		select {
		case <-joined:
		default:
			t.Fatal("pending read")
		}
	}
}

type timedScreen struct {
	testScreen
	ticks int
}

func (s *timedScreen) read() (rune, error) {
	time.Sleep(500 * time.Millisecond)
	s.ticks++
	switch s.ticks {
	case 6, 11:
		return ' ', nil
	case 13:
		return 'q', nil
	}
	return 0, nil
}

func TestDashboardCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var reads []time.Duration
		s := &timedScreen{}
		err := runDashboard(t.Context(), s, dashboard{}, func(context.Context) update {
			reads = append(reads, time.Since(start))
			return update{online: len(reads) != 2, at: time.Now()}
		})
		// Freeze at 3s, skip the fourth second and reload on resume.
		want := []time.Duration{0, 2 * time.Second, 5500 * time.Millisecond}
		if err != nil || !slices.Equal(reads, want) || !strings.Contains(s.String(), "OFFLINE") || !strings.Contains(s.String(), "FROZEN") || !strings.Contains(s.String(), "ONLINE") {
			t.Fatalf("reads %v, error %v, display %q", reads, err, s.String())
		}
	})
}

func TestControlGuidance(t *testing.T) {
	task := store.TaskStatus{ID: 7, ProjectID: 1, Issue: 42, Version: 12, Phase: "Blocked", Role: "Coder", PullRequest: 3, Status: "blocked", Reason: store.StartupResumeSession, RunID: 5, Revision: strings.Repeat("a", 40), RetryRepair: true}
	check := func(want, avoid string) {
		t.Helper()
		tasks := []store.TaskStatus{task}
		d := dashboard{all: true}
		d.apply(update{data: store.Dashboard{Tasks: tasks}})
		d.frame(110, 24)
		d.key('\r')
		for _, out := range []string{formatStatus(tasks, true, 42), d.frame(110, 24)} {
			if !strings.Contains(out, want) || strings.Contains(out, avoid) {
				t.Fatal(out)
			}
		}
	}
	check("--retry-repair 5.12@", "--retry-coding")
	check("batonic task pause 1.42.7.12", "task resume")
	task.Paused = true
	check("batonic task resume 1.42.7.12", "--retry-")
	task.Reason, task.RetryRepair = "termination_unconfirmed", false
	check("Manual recovery", "task resume")
	task.Paused, task.Cancelled = false, true
	check("(cancelled)", "batonic task")
}
