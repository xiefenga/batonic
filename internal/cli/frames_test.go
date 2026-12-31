package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/rivo/uniseg"
	"github.com/xiefenga/batonic/internal/store"
)

func TestEvidenceFrames(t *testing.T) {
	d := dashboard{}
	u := update{at: time.Unix(36000, 0)}
	u.data.Projects = []store.ProjectStatus{{ID: 1, Host: "github.com", Repository: "demo/tools"}}
	for i := range 3 {
		x := int64(i)
		a := store.TaskStatus{ID: x + 1, ProjectID: 1, Host: "github.com", Repository: "demo/tools", Issue: 117 - x, PullRequest: 120 - x, Phase: "Reviewing", HeadSHA: "af2dfe6", CIState: []string{"pending", "passed", "pending"}[i], RunID: 116 - x, Role: "Reviewer", Agent: "Codex", StartedAt: 35000, EndedAt: 35126, Status: "verified"}
		a.Title = []string{"Recover reviews on base drift", "Interactive status dashboard", "Pause and resume tasks"}[i]
		a.Review = []string{"approved", "changes requested", "pending"}[i]
		if i == 0 {
			a.Passed, a.Total = 5, 7
			a.Events = []store.StatusEvent{{At: 35126, Fact: "Reviewer ended"}, {At: 35130, Fact: "Review approved"}, {At: 35132, Fact: "CI pending"}}
		}
		u.data.Tasks = append(u.data.Tasks, a)
	}
	d.apply(u)
	for _, w := range []int{120, 80} {
		frame := d.frame(w, 18)
		t.Logf("width %d\n%s", w, frame)
		if strings.Count(frame, "github.com/demo/tools") != 1 || strings.Count(frame, "Recover reviews") != 2 || !strings.Contains(frame, "Approved") || !strings.Contains(frame, "5/7") || !strings.Contains(frame, "Review approved") {
			t.Fatal(frame)
		}
		if w == 120 && !strings.Contains(frame, "Changes") {
			t.Fatal(frame)
		}
	}
}

func TestDashboardTitleSafety(t *testing.T) {
	d := dashboard{}
	a := store.TaskStatus{ID: 1, Issue: 7, ProjectID: 1, Host: "one", Repository: "org/tools", Title: "FindMe\x1b]8;;\a\r\n\u202e\u2066" + strings.Repeat("工具👩‍💻é", 100), Phase: "AwaitingMerge", HeadSHA: "abc"}
	b := a
	b.ID, b.ProjectID, b.Host, b.Title = 2, 2, "two", ""
	u := update{at: time.Unix(10, 0)}
	u.data.Tasks = []store.TaskStatus{a, b}
	u.data.Projects = []store.ProjectStatus{{ID: 1}, {ID: 2}}
	d.apply(u)
	for _, w := range []int{40, 80, 120} {
		frame := d.frame(w, 22)
		if strings.ContainsAny(frame, "\x1b\a\r\u202e\u2066") || strings.Contains(frame, "Approved") || !strings.Contains(frame, "P1 FindMe") || !strings.Contains(frame, "P2 two/org/tools") {
			t.Fatal(frame)
		}
		for _, line := range strings.Split(frame, "\n") {
			if uniseg.StringWidth(line) > w {
				t.Fatal(line)
			}
		}
	}
	d.views[0].filter = "findme"
	d.frame(80, 18)
	if len(d.rows) != 1 || d.rows[0].id != 1 {
		t.Fatal(d.rows)
	}
	d.key('\r')
	if frame := d.frame(80, 18); !strings.Contains(frame, "FindMe") || strings.ContainsAny(frame, "\x1b\u202e") {
		t.Fatal(frame)
	}
}

func TestTaskActionGroups(t *testing.T) {
	d := dashboard{}
	u := overview()
	tasks := u.data.Tasks
	tasks[2].Reason = "review_missing"
	tasks[3].Phase, tasks[3].Reason = "Blocked", "repair_limit"
	u.data.Tasks = append(tasks, store.TaskStatus{ID: 6, Phase: "Done"}, store.TaskStatus{ID: 7, Cancelled: true})
	d.apply(u)
	if got := d.table(); got != "2 input  2 running  1 ready" || d.rows[0].id != 3 || d.rows[1].id != 4 {
		t.Fatal(got, d.rows)
	}
	d.views[0].filter = "#117"
	d.frame(40, 18)
	d.key('j')
	d.key('\r')
	tasks = u.data.Tasks
	tasks[0].Phase, tasks[0].Reason = "Blocked", "configuration"
	tasks[1].Phase, tasks[1].Reason = "Blocked", "review_conflict"
	d.apply(u)
	frame := d.frame(40, 24)
	if d.views[0].id != 2 || d.views[0].index != 0 || !strings.Contains(frame, "gitlab.com") || !strings.Contains(frame, "review_conflict") || d.table() != "1 input  1 attention" {
		t.Fatal(frame)
	}
	d.key(27)
	d.views[0].filter = ""
	d.key('a')
	if got := d.table(); got != "3 input  1 attention  1 ready  1 done  1 cancelled" {
		t.Fatal(got)
	}
}

func TestTaskPhaseEvidence(t *testing.T) {
	u := overview()
	d := dashboard{theme: theme{ascii: true, reduced: true}}
	d.apply(u)
	task := u.data.Tasks[1]
	check := func(want string) {
		t.Helper()
		if got := d.phase(task); got.label != want {
			t.Fatalf("%+v: got %+v, want %s", task, got, want)
		}
	}
	task.Phase = "Repairing"
	check("Repairing")
	task.RetryRun = true
	check("Retrying")
	d.Active = nil
	d.Verifying = []string{task.Activity}
	check("Verifying")
	d.Verifying = nil
	d.Waiting = []string{task.Activity}
	check("Repairing")
	if got := d.phase(task); got.glyph != "◷" || !strings.Contains(got.next, "next Coder turn") {
		t.Fatal(got)
	}
	d.failed = true
	check("Unverified")
	d.failed = false
	d.online = false
	check("Unverified")
	task = u.data.Tasks[4]
	check("Ready")
	task.Review = "dismissed"
	check("Verifying")
	task.Review = "approved"
	task.CIState = "pending"
	check("Waiting CI")
	task.CIState = "failed"
	check("Verifying")
	task.CIState = "absent"
	check("Ready")
	task.HeadSHA = ""
	check("Verifying")
	for _, reason := range []string{"review_submission_limit", "review_submission_uncertain"} {
		task = store.TaskStatus{Phase: "Blocked", Reason: reason}
		check("Needs input")
	}
	for _, reason := range []string{"permission", "authentication", "authorization", "workspace", "configuration", "termination_unconfirmed", "retry_exhausted"} {
		task = store.TaskStatus{Phase: "Blocked", Reason: reason}
		check("Needs attention")
	}
}

func TestOnceActionDiagnostics(t *testing.T) {
	tasks := overview().data.Tasks[:2]
	tasks[1].Phase, tasks[1].Reason, tasks[1].Status = "Blocked", "review_missing", "blocked"
	tasks[1].Events = []store.StatusEvent{{At: 10, Fact: "Review pending"}}
	got := formatStatus(tasks, false, 117)
	for _, want := range []string{"1 input  1 unverified", "[Needs input]", "reason review_missing", "MR revision", "Review pending", "Head: af2dfe62", "liveness unknown"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	if strings.Index(got, "gitlab.com") > strings.Index(got, "github.com") {
		t.Fatal(got)
	}
}
