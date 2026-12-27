package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLookupOwner(t *testing.T) {
	for _, tc := range []struct {
		actor actor
		valid bool
	}{
		{actor{1, "Alex", "User"}, true}, {actor{2, "alex", "Organization"}, false}, {actor{3, "bob", "User"}, false}, {actor{0, "alex", "User"}, false},
	} {
		a := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/users/alex" || r.Header.Get("Authorization") != "" {
				t.Error("unexpected user lookup")
			}
			_ = json.NewEncoder(w).Encode(tc.actor)
		})
		id, err := a.owner(t.Context(), "alex")
		if (err == nil) != tc.valid || tc.valid && id != 1 {
			t.Errorf("unexpected owner %d %v", id, err)
		}
	}
}

func TestVerifyInstallation(t *testing.T) {
	key := testKey(t)
	app := App{Host: "github.com", OwnerID: 1, AppID: 2, BotID: 3, Slug: "test", BotLogin: "test[bot]", Role: Reviewer}
	for _, scenario := range []string{"reuse", "all", "pending", "other repo", "other app"} {
		t.Run(scenario, func(t *testing.T) {
			a := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /app":
					_ = json.NewEncoder(w).Encode(map[string]any{"id": 2, "slug": "test", "owner": map[string]int{"id": 1}, "permissions": app.Role.permissions(false)})
				case "GET /users/test[bot]":
					_, _ = fmt.Fprint(w, `{"id":3,"type":"Bot","login":"test[bot]"}`)
				case "GET /repos/team/project/installation":
					if scenario == "pending" {
						w.WriteHeader(404)
						return
					}
					i := installation{ID: 4, AppID: 2, Selection: "selected"}
					if scenario == "all" {
						i.Selection = "all"
					}
					if scenario == "other app" {
						i.AppID = 99
					}
					_ = json.NewEncoder(w).Encode(i)
				case "POST /app/installations/4/access_tokens":
					var b struct {
						Repositories []string
						Permissions  map[string]string
					}
					if json.NewDecoder(r.Body).Decode(&b) != nil || !slices.Equal(b.Repositories, []string{"project"}) || !maps.Equal(b.Permissions, Reviewer.permissions(true)) {
						t.Error("expected scoped read-only token")
					}
					repo := "team/project"
					if scenario == "other repo" {
						repo = "team/other"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"token": "secret", "expires_at": time.Now().Add(time.Hour), "permissions": b.Permissions, "repositories": []map[string]any{{"id": 5, "full_name": repo}}})
				default:
					t.Error("unexpected installation request")
				}
			})
			binding, err := a.verifyInstallation(t.Context(), app, key, "team/project")
			if scenario == "reuse" {
				if err != nil || binding != testBinding(Reviewer) {
					t.Fatalf("unexpected binding %v %v", binding, err)
				}
			} else if err == nil || (scenario == "pending") != errors.Is(err, ErrInstallationPending) {
				t.Fatalf("unexpected installation error: %v", err)
			}
		})
	}
}

func TestProtection(t *testing.T) {
	key := testKey(t)
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{403, "secret", "Could not verify"},
		{200, `[]`, "No active ruleset"},
		{200, `[{}]`, "Incomplete"},
		{200, `[{"type":"pull_request"}]`, "cannot bypass"},
		{200, `null`, "Could not verify"},
	} {
		s, err := NewTokenSource(testBinding(Coder), key)
		if err != nil {
			t.Fatal(err)
		}
		s.poller = credential{token: "read-only", expires: time.Now().Add(time.Hour)}
		s.api = mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer read-only" {
				t.Error("wrong token")
			}
			switch r.URL.EscapedPath() {
			case "/repos/team/project":
				_, _ = fmt.Fprint(w, `{"id":5,"full_name":"team/project","default_branch":"release/test"}`)
			case "/repos/team/other":
				_, _ = fmt.Fprint(w, `{"id":6,"full_name":"team/other","default_branch":"main"}`)
			case "/repos/team/project/rules/branches/release%2Ftest":
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			default:
				t.Error("unexpected branch endpoint")
			}
		})
		if _, err := s.DefaultBranch(t.Context(), "team/other"); err == nil {
			t.Fatal("accepted another repository")
		}
		branch, err := s.DefaultBranch(t.Context(), "team/project")
		if err != nil || branch != "release/test" {
			t.Fatalf("default branch %q %v", branch, err)
		}
		warnings, err := s.Protection(t.Context(), "team/project", branch)
		if err != nil || len(warnings) != 2 || !strings.Contains(warnings[0], tc.want) || !strings.Contains(warnings[1], "Human-only") {
			t.Fatalf("warnings %v %v", warnings, err)
		}
	}
}
