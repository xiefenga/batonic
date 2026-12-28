package gitlab

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVerifyProject(t *testing.T) {
	for _, tc := range []struct {
		field, replace string
		warn           bool
	}{
		{"", "", false}, {"/wrong", "", false},
		{`"access_level":30`, `"access_level":20`, false},
		{`"path_with_namespace":"team/sub/demo"`, `"path_with_namespace":"other/demo"`, false},
		{"project_41_bot_", "project_42_bot_", false},
		{`"bot":true`, `"bot":false`, false},
		{"alex Batonic", "other Batonic", false},
		{"api", "read_api", false},
		{`"user_id":`, `"user_id":9`, false},
		{`"username":"alex"`, `"username":"bob"`, false},
		{`"can_push":false`, `"can_push":true`, true},
		{`"protected":true`, `"protected":false`, true},
		{"redirect", "", false},
	} {
		t.Run(tc.field, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				role, ok := strings.CutPrefix(r.Header.Get("Private-Token"), "secret-")
				if !ok || r.Method != "GET" {
					t.Error("missing authentication or unexpected write")
					return
				}
				if tc.field == "redirect" {
					http.Redirect(w, r, "/secret", http.StatusFound)
					return
				}
				id, scope := 2, "write_repository"
				if role == "Reviewer" {
					id, scope = 3, "read_repository"
				}
				var body string
				switch strings.TrimPrefix(r.URL.Path, "/api/v4/") {
				case "projects/team/sub/demo":
					if !strings.Contains(r.RequestURI, "team%2Fsub%2Fdemo") {
						t.Error("unescaped project")
					}
					body = `{"id":41,"path_with_namespace":"team/sub/demo","http_url_to_repo":"https://` + r.Host + `/team/sub/demo.git","default_branch":"main","permissions":{"project_access":{"access_level":30}}}`
					if tc.field == "/wrong" {
						body = strings.ReplaceAll(body, r.Host, "wrong.example")
					}
				case "user":
					body = fmt.Sprintf(`{"id":%d,"bot":true,"name":"alex Batonic %s","username":"project_41_bot_%d","state":"active","email":"bot%d@example.org"}`, id, role, id, id)
				case "users":
					if r.URL.Query().Get("humans") == "true" {
						body = `[{"id":1,"username":"alex","state":"active"}]`
					} else if r.URL.Query().Get("exclude_humans") == "true" {
						body = fmt.Sprintf(`[{"id":%d,"username":"project_41_bot_%d"}]`, id, id)
					}
				case "personal_access_tokens/self":
					body = fmt.Sprintf(`{"user_id":%d,"active":true,"scopes":["api","%s"]}`, id, scope)
				case "projects/team/sub/demo/repository/branches/main":
					body = `{"protected":true,"can_push":false,"developers_can_merge":false}`
				default:
					t.Error("unexpected endpoint")
				}
				if tc.field != "" {
					body = strings.ReplaceAll(body, tc.field, tc.replace)
				}
				_, _ = fmt.Fprint(w, body)
			}))
			defer server.Close()
			p := Project{server.URL, "team/sub/demo", "alex"}
			for _, role := range []string{"Coder", "Reviewer"} {
				b, warnings, err := p.verify(t.Context(), server.Client(), role, "secret-"+role)
				if tc.field != "" && !tc.warn {
					if err == nil || strings.Contains(err.Error(), "secret") {
						t.Fatal("invalid response accepted or leaked")
					}
				} else if err != nil || b.OwnerID != 1 || b.ProjectID != 41 || b.Bot.Name != "alex Batonic "+role || (len(warnings) > 0) != tc.warn {
					t.Fatalf("verification: %v %v %v", b, warnings, err)
				}
			}
		})
	}
}

func TestRepositoryPath(t *testing.T) {
	const host = "https://gitlab.example.com"
	if RepositoryPath(host, host+"/team/group/repo.git") != "team/group/repo" {
		t.Fatal("nested group")
	}
	for _, remote := range []string{"https://secret@gitlab.example.com/a/b", host + ".evil/a/b", host + "/a/../b", host + "/a/b?token", "http://gitlab.example.com/a/b"} {
		if RepositoryPath(host, remote) != "" {
			t.Error("unsafe remote")
		}
	}
}
