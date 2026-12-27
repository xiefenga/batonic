package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/daemon"
)

func TestPollArguments(t *testing.T) {
	for _, args := range [][]string{{}, {"path", "--issue", "0"}, {"path", "--issue", "-1"}, {"path", "--bad"}, {"path", "other"}} {
		var out, diag bytes.Buffer
		if Execute(t.Context(), append([]string{"project", "poll"}, args...), "test", &out, &diag) == nil || diag.Len() == 0 || out.Len() != 0 {
			t.Fatal(args)
		}
	}
	var out, diag bytes.Buffer
	if err := Execute(t.Context(), []string{"project", "poll", "--help"}, "test", &out, &diag); err != nil || !strings.Contains(out.String(), "--issue") {
		t.Fatal(err)
	}
}

func TestTaskDetail(t *testing.T) {
	s := taskDetail(daemon.Result{PullRequest: 7, IssueState: "OPEN", OpenThreads: 1, Rounds: 2, Cleanup: "trees retained", Reason: "closed_unmerged"})
	for _, v := range []string{"PR #7", "issue=OPEN", "open_threads=1", "repairs=2", "trees retained", "closed_unmerged"} {
		if !strings.Contains(s, v) {
			t.Fatalf("missing %s in %s", v, s)
		}
	}
}
