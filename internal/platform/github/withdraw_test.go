package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

func TestWithdrawQueue(t *testing.T) {
	id := platform.MergeIdentity{Host: "github.com", Repository: "org/repo", RepositoryID: 1, OwnerID: 2, CoderID: 3, ReviewerID: 4, MergerID: 5}
	sha := strings.Repeat("a", 40)
	op := platform.MergeWrite{Identity: id, Queue: true, Method: "squash", PullRequest: platform.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: sha}}
	for _, tc := range []struct {
		actor    int
		response string
		ok       bool
	}{{5, "entry", true}, {6, "entry", false}, {5, "other", false}} {
		writes := 0
		m := &Merger{identity: id, token: "secret", api: mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Query     string
				Variables struct{ ID string }
			}
			if r.Method != "POST" || r.URL.Path != "/graphql" || json.NewDecoder(r.Body).Decode(&body) != nil {
				t.Fatal("unexpected request")
			}
			if strings.HasPrefix(body.Query, "mutation") {
				writes++
				if body.Variables.ID != "pr" || !strings.Contains(body.Query, "dequeuePullRequest") {
					t.Fatal(body)
				}
				_, _ = fmt.Fprintf(w, `{"data":{"dequeuePullRequest":{"mergeQueueEntry":{"id":%q}}}}`, tc.response)
				return
			}
			_, _ = fmt.Fprintf(w, `{"data":{"repository":{"databaseId":1,"pullRequest":{"id":"pr","number":7,"state":"OPEN","baseRefName":"main","headRefName":"topic","headRefOid":%q,"headRepository":{"databaseId":1},"author":{"databaseId":3},"mergeQueueEntry":{"id":"entry","enqueuer":{"databaseId":%d}}}}}}`, sha, tc.actor)
		})}
		if got := m.WithdrawQueue(t.Context(), op, "", func() bool { return true }); got != tc.ok || (writes == 1) != (tc.actor == 5) {
			t.Fatal(got, writes)
		}
	}
}
