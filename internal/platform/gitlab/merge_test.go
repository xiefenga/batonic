package gitlab

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

func TestMerger(t *testing.T) {
	id := platform.MergeIdentity{Host: "https://gitlab.example", Repository: "org/repo", RepositoryID: 1, OwnerID: 2, CoderID: 3, ReviewerID: 4, MergerID: 5}
	for _, queue := range []bool{false, true} {
		calls := 0
		sha := strings.Repeat("b", 40)
		m := &Merger{identity: id, token: "secret", client: http.Client{Transport: gitFixtureTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			method, path := "PUT", "merge_requests/7/merge"
			if queue {
				method, path = "POST", "merge_trains/merge_requests/7"
			}
			if r.Method != method || r.URL.String() != id.Host+"/api/v4/projects/1/"+path+"?sha="+sha+"&squash=true" || r.Header.Get("Private-Token") != "secret" {
				t.Error("unsafe request")
			}
			w := httptest.NewRecorder()
			w.WriteHeader(http.StatusConflict)
			return w.Result(), nil
		})}}
		op := platform.MergeWrite{Method: "squash", Identity: id, PullRequest: platform.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: sha}, Queue: queue}
		if receipt, err := m.Submit(t.Context(), op); (err != nil) != queue || receipt.Rejected == queue {
			t.Fatal("wrong conflict classification", receipt, err)
		}
		op.PullRequest.HeadSHA = ""
		if _, err := m.Submit(t.Context(), op); err == nil || calls != 1 || strings.Contains(fmt.Sprintf("%#v", m), "secret") {
			t.Fatal("missing SHA, credential disclosure or fallback")
		}
	}
}

func TestTrainReplacement(t *testing.T) {
	m := &Merger{token: "secret", identity: platform.MergeIdentity{Host: "https://gitlab.example", RepositoryID: 41}, client: http.Client{Transport: gitFixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Path != "/api/v4/projects/41/merge_trains/merge_requests/7" {
			t.Fatal("wrong train request")
		}
		w := httptest.NewRecorder()
		_, _ = fmt.Fprint(w, `{"id":22,"status":"fresh","merge_request":{"iid":7,"project_id":41}}`)
		return w.Result(), nil
	})}}
	for _, id := range []string{"21", "22"} {
		result, err := m.QueueResult(t.Context(), 7, id)
		if err != nil || result.Rejected || result.Queued != (id == "22") {
			t.Fatal(result, err)
		}
	}
}

func TestMergerProjectBot(t *testing.T) {
	p := Project{Host: "https://gitlab.example", Owner: "alex", Repository: "team/demo"}
	data := map[string]string{
		"projects/team%2Fdemo": `{"id":41,"path_with_namespace":"team/demo","http_url_to_repo":"https://gitlab.example/team/demo.git","default_branch":"main","permissions":{"project_access":{"access_level":30}}}`,
		"user":                 `{"id":9,"bot":true,"name":"alex Batonic Merger","username":"project_41_bot_9","state":"active","email":"bot9@example.org"}`,
		"users?username=project_41_bot_9&exclude_humans=true": `[{"id":9,"username":"project_41_bot_9"}]`,
		"users?username=alex&humans=true":                     `[{"id":1,"username":"alex","state":"active"}]`,
		"personal_access_tokens/self":                         `{"user_id":9,"active":true,"scopes":["api"]}`,
	}
	for _, tc := range []struct{ from, to string }{
		{"", ""},
		{`"api"`, `"api","write_repository"`},
		{`"bot":true`, `"bot":false`},
		{"Batonic Merger", "Batonic Coder"},
		{`"access_level":30`, `"access_level":40`},
	} {
		b, _, err := p.verifyBinding(mergerRole, "synthetic", func(path string, out any) bool {
			return json.Unmarshal([]byte(strings.ReplaceAll(data[path], tc.from, tc.to)), out) == nil
		})
		if tc.from == "" && (err != nil || b.Bot.ID != 9) || tc.from != "" && err == nil {
			t.Fatal(tc.from, err)
		}
	}
	if _, _, err := p.Verify(t.Context(), mergerRole, "synthetic"); err == nil {
		t.Fatal("exposed agent binding")
	}
}

func TestConfirmMerge(t *testing.T) {
	id := platform.MergeIdentity{Host: "https://gitlab.example", Repository: "org/repo", RepositoryID: 1, OwnerID: 2, CoderID: 3, ReviewerID: 4, MergerID: 5}
	sha := strings.Repeat("a", 40)
	m := &Merger{identity: id, token: "secret", client: http.Client{Transport: gitFixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Path != "/api/v4/projects/1/merge_requests/7" {
			t.Fatal("unsafe recovery request")
		}
		w := httptest.NewRecorder()
		_, _ = fmt.Fprintf(w, `{"id":8,"iid":7,"project_id":1,"source_project_id":1,"target_project_id":1,"state":"merged","author":{"id":3},"source_branch":"topic","target_branch":"main","sha":%q}`, sha)
		return w.Result(), nil
	})}}
	op := platform.MergeWrite{Method: "squash", Identity: id, Queue: true, PullRequest: platform.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: sha}}
	if merged, err := m.ConfirmMerge(t.Context(), op); err != nil || !merged {
		t.Fatal(merged, err)
	}
	op.PullRequest.HeadSHA = strings.Repeat("b", 40)
	if merged, err := m.ConfirmMerge(t.Context(), op); err == nil || merged {
		t.Fatal("wrong revision")
	}
}

func TestMergeMethod(t *testing.T) {
	id := platform.MergeIdentity{Host: "https://gitlab.example", Repository: "org/repo", RepositoryID: 1, OwnerID: 2, CoderID: 3, ReviewerID: 4, MergerID: 5}
	op := platform.MergeWrite{Identity: id, PullRequest: platform.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: strings.Repeat("b", 40)}}
	for _, tc := range []struct {
		method, setting string
		ok              bool
	}{
		{"squash", "always", true}, {"squash", "default_off", true}, {"squash", "never", false}, {"squash", "", false}, {"merge", "always", false}, {"merge", "default_on", true}, {"rebase", "never", false},
	} {
		op.Method = tc.method
		m := Merger{identity: id, token: "secret", client: http.Client{Transport: gitFixtureTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.URL.Path != "/api/v4/projects/1" {
				t.Fatal(r.URL)
			}
			w := httptest.NewRecorder()
			_, _ = fmt.Fprintf(w, `{"id":1,"merge_method":"merge","squash_option":%q}`, tc.setting)
			return w.Result(), nil
		})}}
		for _, op.Queue = range []bool{false, true} {
			if err := m.VerifyMethod(t.Context(), op); (err == nil) != tc.ok {
				t.Fatal(tc, err)
			}
		}
	}
}

func TestMergerPolicy(t *testing.T) {
	id := platform.MergeIdentity{Host: "https://gitlab.example", Repository: "org/repo", RepositoryID: 1, OwnerID: 2, CoderID: 3, ReviewerID: 4, MergerID: 5}
	pr := platform.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: strings.Repeat("a", 40)}
	const project = `{"id":1,"merge_trains_enabled":true,"only_allow_merge_if_pipeline_succeeds":true}`
	const mr = `{"id":10,"iid":7,"project_id":1,"source_project_id":1,"target_project_id":1,"source_branch":"topic","target_branch":"main","author":{"id":3},"sha":"SHA","state":"opened","draft":false,"has_conflicts":false,"detailed_merge_status":"mergeable","blocking_discussions_resolved":true,"user":{"can_merge":true},"merge_when_pipeline_succeeds":false}`
	for _, tc := range []struct {
		from, to       string
		allowed, queue bool
	}{
		{"SHA", pr.HeadSHA, true, true}, {`"merge_trains_enabled":true`, `"merge_trains_enabled":false`, true, false},
		{`"merge_trains_enabled":true`, `"merge_trains_enabled":null`, false, false},
		{`"blocking_discussions_resolved":true`, `"blocking_discussions_resolved":false`, false, false},
		{`"draft":false`, `"draft":true`, false, false}, {`"can_merge":true`, `"can_merge":false`, false, false},
		{`"can_push":false`, `"can_push":true`, false, false}, {"mergeable", "requested_changes", false, false}, {"SHA", "stale", false, false}, {"topic", "other", false, false},
	} {
		m := Merger{identity: id, token: "secret", client: http.Client{Transport: gitFixtureTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.Header.Get("Private-Token") != "secret" {
				t.Fatal("invalid policy request")
			}
			raw := project
			switch r.URL.Path {
			case "/api/v4/projects/1":
			case "/api/v4/projects/1/repository/branches/main":
				raw = `{"name":"main","protected":true,"can_push":false}`
			case "/api/v4/projects/1/merge_requests/7":
				raw = mr
			default:
				t.Fatal(r.URL.Path)
			}
			w := httptest.NewRecorder()
			_, _ = fmt.Fprint(w, strings.ReplaceAll(strings.Replace(raw, tc.from, tc.to, 1), "SHA", pr.HeadSHA))
			return w.Result(), nil
		})}}
		got, err := m.Policy(t.Context(), pr)
		if (err == nil) != tc.allowed || got.Queue != tc.queue || got.RequirePipeline != tc.allowed {
			t.Fatal(tc, got, err)
		}
	}
}
