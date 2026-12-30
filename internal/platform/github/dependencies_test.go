package github

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

func TestDependencyPages(t *testing.T) {
	const path = "/repos/org/repo/issues/9/dependencies/blocked_by"
	denied := false
	s := pollSource(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			t.Fatal(r.URL.Path)
		}
		if r.URL.Query().Get("page") == "1" {
			w.Header().Set("Link", "<https://api.github.com"+path+"?page=2>; rel=\"next\"")
			_, _ = fmt.Fprint(w, `[{"number":42,"id":12,"repository_url":"https://api.github.com/repos/org/repo","state":"closed","issue_dependencies_summary":{"blocked_by":2}}]`)
		} else if denied {
			w.WriteHeader(403)
		} else {
			_, _ = fmt.Fprint(w, `[{"number":42,"id":13,"repository_url":"https://api.github.com/repos/org/other"}]`)
		}
	})
	links, err := s.Blockers(t.Context(), "org/repo", 9)
	if err != nil || len(links) != 2 || links[0].BlockedBy != 2 || links[0].External || !links[1].External {
		t.Fatal(links, err)
	}
	denied = true
	if partial, err := s.Blockers(t.Context(), "org/repo", 9); err == nil || partial != nil {
		t.Fatal(partial, err)
	}
}

func TestDependencyChanges(t *testing.T) {
	page := func(state string, more bool) string {
		return fmt.Sprintf(`{"data":{"repository":{"databaseId":5,"nameWithOwner":"test/project","defaultBranchRef":{"name":"main"},"issue":{"fullDatabaseId":"4294967297","number":42,"closedByPullRequestsReferences":{"nodes":[{"number":7,"state":%q,"baseRefName":"main","baseRepository":{"databaseId":5}}],"pageInfo":{"hasNextPage":%t,"endCursor":"next-pulls"}}}}}}`, state, more)
	}
	s := pullSource(t, page("CLOSED", true), page("MERGED", false))
	changes, err := s.ClosingChanges(t.Context(), "test/project", platform.Dependency{Number: 42, ID: 4294967297})
	if err != nil || len(changes) != 2 || changes[0].Merged || !changes[1].Merged || changes[1].Target != "main" {
		t.Fatal(changes, err)
	}
}
