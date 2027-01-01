package gitlab

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

func TestWithdrawQueue(t *testing.T) {
	id := platform.MergeIdentity{Host: "https://gitlab.example", Repository: "org/repo", RepositoryID: 1, OwnerID: 2, CoderID: 3, ReviewerID: 4, MergerID: 5}
	sha := strings.Repeat("a", 40)
	op := platform.MergeWrite{Identity: id, Queue: true, Method: "squash", PullRequest: platform.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: sha}}
	for _, tc := range []struct {
		receipt string
		actor   int
		ok      bool
	}{{"21", 5, true}, {"22", 5, false}, {"21", 6, false}} {
		writes := 0
		m := &Merger{identity: id, token: "secret", client: http.Client{Transport: gitFixtureTransport(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			switch r.Method + " " + r.URL.Path {
			case "GET /api/v4/projects/1/merge_trains/merge_requests/7":
				_, _ = fmt.Fprintf(w, `{"id":21,"status":"fresh","merge_request":{"iid":7,"project_id":1},"user":{"id":%d},"target_branch":"main"}`, tc.actor)
			case "POST /api/v4/projects/1/merge_requests/7/cancel_auto_merge":
				writes++
				fallthrough
			case "GET /api/v4/projects/1/merge_requests/7":
				_, _ = fmt.Fprintf(w, `{"id":15,"iid":7,"state":"opened","author":{"id":3},"source_project_id":1,"target_project_id":1,"project_id":1,"source_branch":"topic","target_branch":"main","sha":%q,"merge_when_pipeline_succeeds":false}`, sha)
			default:
				t.Fatal(r.URL)
			}
			return w.Result(), nil
		})}}
		if got := m.WithdrawQueue(t.Context(), op, tc.receipt, func() bool { return true }); got != tc.ok || (writes == 1) != tc.ok {
			t.Fatal(got, writes)
		}
	}
}
