package store

import (
	"reflect"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

func TestStatusUpgradeAndObservations(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	s := openStore(t, home)
	task := trackedPR(t, s)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func() TaskStatus {
		t.Helper()
		d, err := ReadDashboard(ctx, home, task.Issue)
		check(err)
		if len(d.Tasks) != 1 || d.Tasks[0].Version != task.Version || d.Tasks[0].RepairRounds != 0 {
			t.Fatalf("unexpected task state %+v", d.Tasks)
		}
		return d.Tasks[0]
	}
	_, err := s.db.ExecContext(ctx, `DROP TRIGGER task_progress; DROP TRIGGER run_started; DROP TRIGGER run_ended; DROP TABLE task_events; DROP TABLE task_display; PRAGMA user_version=11`)
	check(err)
	check(s.Close())
	if got := read(); got.Title != "" || got.Review != "" {
		t.Fatal(got)
	}
	s = openStore(t, home)
	for _, name := range []string{"One", "新しい\n題\u202e\x1b[2J", ""} {
		check(s.SaveTitle(ctx, task.ProjectID, task.Issue, name))
	}
	r := platform.Revision{HeadSHA: task.HeadSHA, Verdict: "APPROVED", ReviewObserved: true}
	ci := platform.CI{HeadSHA: task.HeadSHA, State: "pending", Passed: 5, Total: 7}
	observe := func() { check(s.ObserveStatus(ctx, task, 16, r, &ci)) }
	observe()
	first := read()
	if first.Title != "新しい 題 [2J" || first.Review != "approved" || first.Total != 7 || first.Passed != 5 || first.CIState != "pending" {
		t.Fatal(first)
	}
	observe()
	check(s.Close())
	s = openStore(t, home)
	if got := read(); !reflect.DeepEqual(first, got) {
		t.Fatal(got)
	}
	r.Verdict = "CHANGES_REQUESTED"
	ci = platform.CI{HeadSHA: task.HeadSHA, State: "passed"}
	observe()
	if got := read(); got.Review != "changes requested" || got.CIState != "passed" || len(got.Events) != 3 || got.Events[2].Fact != "CI passed" {
		t.Fatal(got)
	}
	r.Verdict = "DISMISSED"
	observe()
	if got := read(); got.Review != "dismissed" {
		t.Fatal(got)
	}
	r.Verdict = ""
	observe()
	if got := read(); got.Review != "pending" {
		t.Fatal(got)
	}
	r.Verdict = "APPROVED"
	check(s.ObserveStatus(ctx, task, 17, r, nil))
	if got := read(); got.Review != "" {
		t.Fatal(got)
	}
	r.HeadSHA = "stale"
	observe()
	if got := read(); got.Review != "" || got.Total != 0 || got.CIState != "" {
		t.Fatal(got)
	}
	old := task
	task = mustTask(t)(s.Transition(ctx, task, "Blocked", "head_changed", ""))
	r.HeadSHA = task.HeadSHA
	check(s.ObserveStatus(ctx, old, 16, r, &ci))
	if got := read(); got.Review != "" || got.Events[2].Fact != "Blocked" {
		t.Fatal(got)
	}
}

func TestTitleBound(t *testing.T) {
	prefix := strings.Repeat("a", 1023)
	if got := DisplayTitle(prefix + "e\u0301"); got != prefix {
		t.Fatal(len(got))
	}
}
