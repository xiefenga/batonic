package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestPersonalAccess(t *testing.T) {
	push := true
	a := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("wrong token")
		}
		switch r.URL.Path {
		case "/user":
			_, _ = fmt.Fprint(w, `{"id":3,"type":"User","login":"alex"}`)
		case "/repos/test/project":
			_, _ = fmt.Fprintf(w, `{"id":5,"full_name":"test/project","default_branch":"main","permissions":{"push":%t}}`, push)
		default:
			t.Fatal(r.URL.Path)
		}
	})
	b, login, e := a.personal(t.Context(), "test/project", "fixture")
	if e != nil || login != "alex" || b.OwnerID != 3 || b.BotID != 3 || b.RepositoryID != 5 {
		t.Fatal(b, e)
	}
	var pr pullIdentity
	if e = json.Unmarshal([]byte(strings.Replace(pullFixture, "Bot", "User", 1)), &pr); e != nil || !pr.matches(b, "main", workspaceSHA) {
		t.Fatal(e)
	}
	if pr.matches(b, "other", workspaceSHA) || pr.matches(b, "main", strings.Repeat("b", 40)) || pr.matches(testBinding(Coder), "main", workspaceSHA) {
		t.Fatal("unrelated change")
	}
	push = false
	if _, _, e = a.personal(t.Context(), "test/project", "fixture"); e == nil {
		t.Fatal("no push permission")
	}
}
