package gitlab

import (
	"strings"
	"testing"
)

func TestDependencyDirection(t *testing.T) {
	f := responses()
	f["issues/9/links"] = `[{"link_type":"blocks"},{"link_type":"relates_to"}]`
	f["issues/9/links:2"] = `[{"project_id":1,"iid":2,"id":42,"link_type":"is_blocked_by"},{"project_id":2,"iid":2,"id":43,"link_type":"is_blocked_by"}]`
	r := f.reader(t)
	links, err := r.Blockers(t.Context(), "team/project", 9)
	if err != nil || len(links) != 2 || links[0].External || !links[1].External {
		t.Fatal(links, err)
	}
	for _, state := range []string{"closed", "opened", "merged"} {
		f["issues/2/closed_by"] = "[" + strings.Replace(fixtureMR, "opened", state, 1) + "]"
		changes, err := r.ClosingChanges(t.Context(), "team/project", links[0])
		if err != nil || len(changes) != 1 || changes[0].Merged != (state == "merged") || changes[0].Target != "release" {
			t.Fatal(changes, err)
		}
	}
	f["issues/2"] = strings.Replace(fixtureIssue, `"id":42`, `"id":42,"blocking_issues_count":1`, 1)
	if _, err := r.ClosingChanges(t.Context(), "team/project", links[0]); err == nil {
		t.Fatal("merged MR masked an invisible blocker")
	}
	links[0].VisibleBlockers = 1
	if _, err := r.ClosingChanges(t.Context(), "team/project", links[0]); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"missing", "incomplete", "null", "[{}]"} {
		f["issues/9/links:2"] = body
		if partial, err := r.Blockers(t.Context(), "team/project", 9); err == nil || partial != nil {
			t.Fatal(partial, err)
		}
	}
}
