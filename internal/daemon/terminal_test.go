package daemon

import (
	"os"
	"strings"
	"testing"
)

func TestTerminalObservation(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"closed issue", "open issue", "closed unmerged", "unverified merger", "merged after block"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			d, g, task := gatedTask(t)
			ctx := t.Context()
			g.r.Merged, g.r.MergedByType = true, "User"
			if scenario == "closed issue" {
				g.r.IssueState = "CLOSED"
			}
			if scenario == "closed unmerged" {
				g.r.Merged, g.r.Closed = false, true
			}
			if scenario == "unverified merger" {
				g.r.MergedByType = "Bot"
			}
			if scenario == "merged after block" {
				if _, err := d.db.Transition(ctx, task, "Blocked", "permission", ""); err != nil {
					t.Fatal(err)
				}
			}
			// A targeted pass must read the tracked PR even after the issue
			// no longer qualifies for new work.
			src := d.source.(*offlineSource)
			src.revoked = true
			results, err := d.run(ctx, 42, Resume{})
			if err != nil || len(results) != 1 {
				t.Fatal(err, results)
			}
			r := results[0]
			saved, err := d.db.Task(ctx, task.ProjectID, task.Issue)
			if err != nil || saved.IssueState != strings.ToLower(g.r.IssueState) || r.IssueState != g.r.IssueState {
				t.Fatal(saved, r, err)
			}
			_, err = os.Stat(task.Workspace)
			switch scenario {
			case "closed unmerged":
				if err != nil || r.Phase != "Blocked" || r.Reason != "closed_unmerged" {
					t.Fatal(r, err)
				}
			case "unverified merger":
				if err != nil || r.Phase != "Done" || !strings.Contains(r.Cleanup, "retained") {
					t.Fatal(r, err)
				}
			default:
				if !os.IsNotExist(err) || r.Phase != "Done" || !strings.Contains(r.Cleanup, "removed") {
					t.Fatal(r, err)
				}
			}
		})
	}
}

func TestMergeAfterUnconfirmedTermination(t *testing.T) {
	t.Parallel()
	d, r, task := unreapedReview(t)
	r.revision.Merged, r.revision.MergedByType = true, "User"
	got := reviewPass(t, d, "Done")
	for _, path := range []string{task.Workspace, task.RunWorkspace} {
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
	if !strings.Contains(got.Cleanup, "retained") || !strings.Contains(got.Cleanup, "termination") {
		t.Fatal(got)
	}
}
