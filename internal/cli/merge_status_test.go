package cli

import (
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/store"
)

func TestMergeStatus(t *testing.T) {
	for _, state := range []string{"pending", "queued", "rejected", "merged"} {
		task := store.TaskStatus{Phase: "AwaitingMerge", Review: "approved", CIState: "passed", Issue: 42, PullRequest: 7, MergeState: state}
		out := formatStatus([]store.TaskStatus{task}, true, 42)
		if strings.Contains(out, "Ready") || !strings.Contains(out, "Merge request status: "+state) {
			t.Fatal(out)
		}
	}
}
