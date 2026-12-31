package github

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

func TestMerger(t *testing.T) {
	id := platform.MergeIdentity{Host: "github.com", Repository: "org/repo", RepositoryID: 1, OwnerID: 2, CoderID: 3, ReviewerID: 4, MergerID: 5}
	if !maps.Equal(mergerRole.permissions(false), map[string]string{"metadata": "read", "contents": "write", "pull_requests": "read"}) {
		t.Fatal("excess permissions")
	}
	if _, err := NewTokenSource(Binding{Host: id.Host, Role: mergerRole, OwnerID: 2, AppID: 6, BotID: 5, InstallationID: 7, RepositoryID: 1}, testKey(t)); err == nil {
		t.Fatal("agent obtained Merger credentials")
	}
	for _, queue := range []bool{false, true} {
		calls := 0
		sha := strings.Repeat("a", 40)
		m := &Merger{identity: id, token: "secret", api: mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			path := "/repos/org/repo/pulls/7/merge"
			want := map[string]string{"sha": sha}
			if queue {
				path += "-async"
				want["merge_action"] = "merge_queue"
			} else {
				want["merge_method"] = "squash"
			}
			var got map[string]string
			if r.Method != "PUT" || r.URL.RequestURI() != path || r.Header.Get("Authorization") != "Bearer secret" || json.NewDecoder(r.Body).Decode(&got) != nil || !maps.Equal(got, want) {
				t.Error("unsafe request")
			}
			w.WriteHeader(http.StatusConflict)
		})}
		op := platform.MergeWrite{Method: "squash", Identity: id, PullRequest: platform.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: sha}, Queue: queue}
		if receipt, err := m.Submit(t.Context(), op); (err != nil) != queue || receipt.Rejected == queue {
			t.Fatal("wrong conflict classification", receipt, err)
		}
		op.Identity.MergerID = id.CoderID
		if _, err := m.Submit(t.Context(), op); err == nil || calls != 1 || strings.Contains(fmt.Sprintf("%#v", m), "secret") {
			t.Fatal("credential isolation or fallback")
		}
	}
}

func TestQueueResult(t *testing.T) {
	const uuid = "630b9d5e-3f2a-4f7e-8b0c-2d5f9a8c1e42"
	for _, status := range []string{"enqueued", "failed", "pending", "merged", "unknown"} {
		m := &Merger{token: "secret", identity: platform.MergeIdentity{Repository: "org/repo"}, api: mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.Path != "/repos/org/repo/pulls/7/merge-async/"+uuid {
				t.Fatal("wrong async request")
			}
			_, _ = fmt.Fprintf(w, `{"status":%q}`, status)
		})}
		result, err := m.QueueResult(t.Context(), 7, uuid)
		if err != nil || result.ID != uuid || result.Queued != (status == "enqueued") || result.Rejected != (status == "failed") {
			t.Fatal(result, err)
		}
	}
}

func TestConfirmMerge(t *testing.T) {
	id := platform.MergeIdentity{Host: "github.com", Repository: "org/repo", RepositoryID: 1, OwnerID: 2, CoderID: 3, ReviewerID: 4, MergerID: 5}
	sha := strings.Repeat("a", 40)
	m := &Merger{identity: id, token: "secret", api: mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/repos/org/repo/pulls/7" {
			t.Fatal("unsafe recovery request")
		}
		_, _ = fmt.Fprintf(w, `{"number":7,"state":"closed","merged":true,"user":{"id":3,"type":"Bot"},"head":{"ref":"topic","sha":%q,"repo":{"id":1}},"base":{"ref":"main","repo":{"id":1}}}`, sha)
	})}
	op := platform.MergeWrite{Method: "squash", Identity: id, PullRequest: platform.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: sha}}
	if merged, err := m.ConfirmMerge(t.Context(), op); err != nil || !merged {
		t.Fatal(merged, err)
	}
	op.PullRequest.HeadSHA = strings.Repeat("b", 40)
	if merged, err := m.ConfirmMerge(t.Context(), op); err == nil || merged {
		t.Fatal("wrong revision")
	}
}

func TestMergeMethod(t *testing.T) {
	id := platform.MergeIdentity{Host: "github.com", Repository: "org/repo", RepositoryID: 1, OwnerID: 2, CoderID: 3, ReviewerID: 4, MergerID: 5}
	op := platform.MergeWrite{Identity: id, Method: "squash", PullRequest: platform.PullRequest{Number: 7, Branch: "topic", Target: "release/main", HeadSHA: strings.Repeat("b", 40)}}
	for _, tc := range []struct {
		queue         bool
		method, rules string
		ok            bool
	}{
		{false, "squash", "", true}, {false, "merge", "", false},
		{true, "squash", `[{"type":"merge_queue","parameters":{"merge_method":"SQUASH"}}]`, true},
		{true, "squash", `[{"type":"merge_queue","parameters":{"merge_method":"MERGE"}}]`, false},
		{true, "squash", `[{"type":"merge_queue"}]`, false},
		{true, "squash", `[]`, false},
	} {
		op.Queue, op.Method = tc.queue, tc.method
		m := Merger{identity: id, token: "secret", api: mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" {
				t.Fatal("policy check wrote")
			}
			switch r.URL.RequestURI() {
			case "/repos/org/repo":
				_, _ = fmt.Fprint(w, `{"id":1,"allow_squash_merge":true}`)
			case "/repos/org/repo/rules/branches/release%2Fmain?per_page=100":
				_, _ = fmt.Fprint(w, tc.rules)
			default:
				t.Fatal(r.URL)
			}
		})}
		if err := m.VerifyMethod(t.Context(), op); (err == nil) != tc.ok {
			t.Fatal(tc, err)
		}
	}
}

func TestMergerPolicy(t *testing.T) {
	id := platform.MergeIdentity{Host: "github.com", Repository: "org/repo", RepositoryID: 1, OwnerID: 2, CoderID: 3, ReviewerID: 4, MergerID: 5}
	pr := platform.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: strings.Repeat("a", 40)}
	const template = `{"data":{"repository":{"databaseId":1,"viewerPermission":"WRITE","pullRequest":{"number":7,"state":"OPEN","headRefOid":"SHA","headRefName":"topic","baseRefName":"main","baseRef":{"refUpdateRule":{"viewerCanPush":false}},"author":{"databaseId":3},"headRepository":{"databaseId":1},"isDraft":false,"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","viewerCanMergeAsAdmin":false,"isMergeQueueEnabled":true,"isInMergeQueue":false,"stack":null,"autoMergeRequest":null}}}}`
	for _, tc := range []struct {
		from, to       string
		allowed, queue bool
	}{
		{"SHA", pr.HeadSHA, true, true}, {`"isMergeQueueEnabled":true`, `"isMergeQueueEnabled":false`, true, false},
		{`"viewerCanPush":false`, `"viewerCanPush":true`, false, false}, {"WRITE", "ADMIN", false, false}, {"CLEAN", "BLOCKED", false, false}, {"topic", "other", false, false},
		{`"stack":null`, `"stack":{}`, false, false}, {`"stack":null,`, "", false, false},
		{`"viewerCanMergeAsAdmin":false`, `"viewerCanMergeAsAdmin":true`, false, false},
		{`"isMergeQueueEnabled":true`, `"isMergeQueueEnabled":null`, false, false},
		{`"isInMergeQueue":false`, `"isInMergeQueue":true`, false, false},
		{`"isDraft":false`, `"isDraft":true`, false, false}, {"SHA", "stale", false, false},
	} {
		m := Merger{identity: id, token: "secret", api: mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.URL.Path != "/graphql" || r.Header.Get("Authorization") != "Bearer secret" {
				t.Fatal("invalid policy request")
			}
			_, _ = fmt.Fprint(w, strings.ReplaceAll(strings.Replace(template, tc.from, tc.to, 1), "SHA", pr.HeadSHA))
		})}
		got, err := m.Policy(t.Context(), pr)
		if (err == nil) != tc.allowed || got.Queue != tc.queue {
			t.Fatal(tc, got, err)
		}
	}
}

func TestMergeQueueRefusal(t *testing.T) {
	id := platform.MergeIdentity{Host: "github.com", Repository: "org/repo", RepositoryID: 1, OwnerID: 2, CoderID: 3, ReviewerID: 4, MergerID: 5}
	op := platform.MergeWrite{Method: "squash", Identity: id, Queue: true, PullRequest: platform.PullRequest{Number: 7, Branch: "topic", Target: "main", HeadSHA: strings.Repeat("a", 40)}}
	for _, code := range []int{http.StatusBadRequest, http.StatusConflict, http.StatusBadGateway} {
		m := &Merger{identity: id, token: "secret", api: mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "PUT" || r.URL.Path != "/repos/org/repo/pulls/7/merge-async" {
				t.Fatal("unexpected fallback")
			}
			w.WriteHeader(code)
		})}
		got, err := m.Submit(t.Context(), op)
		refused := code == http.StatusBadRequest
		if (err == nil) != refused || got != (platform.MergeReceipt{Rejected: refused}) {
			t.Fatal(code, got, err)
		}
	}
}
