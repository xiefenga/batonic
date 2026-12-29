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
