package gitlab

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	fixtureIssue = `{"id":42,"iid":2,"project_id":1,"state":"opened","title":"task","description":"body","updated_at":"2026-12-01T12:00:00Z","assignees":[{"id":7,"username":"alex"}],"labels":["implement","ready"]}`
	fixtureNote  = `{"id":8,"system":true,"author":{"id":5},"body":"assigned to @alex","created_at":"2026-11-01T12:00:00Z"}`
	fixtureLabel = `{"id":9,"resource_type":"Issue","resource_id":42,"user":{"id":6},"action":"add","label":{"name":"implement"},"created_at":"2026-11-01T12:00:00Z"}`
	fixtureSHA   = "0123456789012345678901234567890123456789"
	fixtureMR    = `{"id":43,"iid":3,"project_id":1,"source_project_id":1,"target_project_id":1,"source_branch":"fix/2","target_branch":"release","author":{"id":4},"sha":"` + fixtureSHA + `","state":"opened"}`
)

type fixtures map[string]string

func responses() fixtures {
	ready := strings.NewReplacer("implement", "ready", `"id":9`, `"id":10`).Replace(fixtureLabel)
	return fixtures{
		"issues":                           "[" + fixtureIssue + "]",
		"issues:2":                         `[{"id":41,"iid":1,"project_id":1,"state":"opened"}]`,
		"issues/2":                         fixtureIssue,
		"issues/2/notes":                   "[" + fixtureNote + "," + fixtureNote + "]",
		"issues/2/resource_label_events":   "[" + fixtureLabel + "]",
		"issues/2/resource_label_events:2": "[" + ready + "," + fixtureLabel + "]",
		"members/all/5":                    `{"id":5,"access_level":30,"state":"active"}`,
		"members/all/6":                    `{"id":6,"access_level":20,"state":"active"}`,
		"issues/2/closed_by":               "[" + fixtureMR + "]",
		"issues/2/related_merge_requests":  "[" + fixtureMR + "]",
		"merge_requests":                   "[" + fixtureMR + "]",
		"merge_requests/3":                 fixtureMR,
		"merge_requests/3/closes_issues":   "[" + fixtureIssue + "]",
		"repository/branches/fix/2":        `{"name":"fix/2","commit":{"id":"` + fixtureSHA + `"}}`,
	}
}

func (f fixtures) reader(t *testing.T) *Reader {
	t.Helper()
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.URL.Path, "/api/v4/projects/1/")
		if r.URL.Path == "/api/v4/projects/1" {
			key = ""
			ok = true
		}
		if !ok || r.Method != "GET" || r.Header.Get("Private-Token") != "test-secret" {
			t.Error("unexpected request")
		}
		q := r.URL.Query()
		if key == "issues" && (q.Get("state") != "opened" || q.Get("scope") != "all") {
			t.Error("missing filters")
		}
		if key == "merge_requests" && q.Get("source_branch") != "fix/2" {
			t.Error("missing branch")
		}
		if page := q.Get("page"); page != "" && page != "1" {
			key += ":" + page
		}
		if _, more := f[key+":2"]; more {
			w.Header().Set("X-Next-Page", "2")
		}
		body, ok := f[key]
		if !ok {
			t.Errorf("unexpected endpoint %s", key)
		}
		switch body {
		case "timeout":
			<-r.Context().Done()
		case "missing":
			http.Error(w, "test-secret", http.StatusNotFound)
		case "limit":
			http.Error(w, "test-secret", http.StatusTooManyRequests)
		case "incomplete":
			w.Header().Set("X-Total-Pages", "3")
			_, _ = fmt.Fprint(w, "[]")
		default:
			_, _ = fmt.Fprint(w, body)
		}
	}))
	t.Cleanup(s.Close)
	reader, err := NewReader(Binding{Project: Project{Host: s.URL, Repository: "team/project", Owner: "alex"}, ProjectID: 1, OwnerID: 7, Role: "Coder", Bot: Bot{ID: 4}}, "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	reader.client.Transport = s.Client().Transport
	return reader
}

func TestPollIssues(t *testing.T) {
	labels := []string{"implement", "ready"}
	r := responses().reader(t)
	issues, err := r.PollIssues(t.Context(), labels)
	if err != nil || len(issues) != 2 || !issues[0].Eligible || issues[0].Body != "body" || issues[1].Eligible {
		t.Fatalf("%+v %v", issues, err)
	}
	refreshed, err := r.RecheckIssue(t.Context(), 2, labels)
	if err != nil || refreshed != issues[0] {
		t.Fatalf("%+v %v", refreshed, err)
	}
}

func TestTriggerEvidence(t *testing.T) {
	for name, tc := range map[string]struct{ key, from, to string }{
		"additional owner":      {"issues/2", `[{"id":7`, `[{"id":8},{"id":7`},
		"wrong owner":           {"issues/2", `"id":7`, `"id":8`},
		"missing label":         {"issues/2", "ready", "other"},
		"closed":                {"issues/2", "opened", "closed"},
		"comment":               {"issues/2/notes", "true", "false"},
		"ambiguous":             {"issues/2/notes", "@alex", "@alex and @bob"},
		"guest assigner":        {"members/all/5", "30", "10"},
		"guest labeler":         {"members/all/6", "20", "10"},
		"blocked":               {"members/all/6", "active", "blocked"},
		"wrong actor":           {"members/all/5", `"id":5`, `"id":6`},
		"missing history":       {"issues/2/resource_label_events:2", "ready", "other"},
		"unrelated label first": {"issues/2/resource_label_events", "implement", "other"},
		"unrelated label last":  {"issues/2/resource_label_events:2", "implement", "other"},
		"conflicting replay":    {"issues/2/resource_label_events:2", "add", "remove"},
	} {
		t.Run(name, func(t *testing.T) {
			f := responses()
			f[tc.key] = strings.ReplaceAll(f[tc.key], tc.from, tc.to)
			i, err := f.reader(t).RecheckIssue(t.Context(), 2, []string{"implement", "ready"})
			if err != nil || i.Eligible || i.SkipReason == "" || i.Body != "" {
				t.Fatalf("%+v %v", i, err)
			}
		})
	}
}

func TestPartialTriggerSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		incomplete   bool
	}{
		{"removed labels without assignees", `"labels":[]`, false},
		{"removed assignees without labels", `"assignees":[]`, false},
		{"omitted assignees", `"labels":["implement","ready"]`, true},
		{"omitted labels", `"assignees":[{"id":7,"username":"alex"}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, timestamp := range []string{"", `"updated_at":"2026-12-01T12:00:00Z",`} {
				f := responses()
				f["issues/2"] = `{"id":42,"iid":2,"project_id":1,"state":"opened",` + timestamp + tc.fields + "}"
				i, err := f.reader(t).RecheckIssue(t.Context(), 2, []string{"implement", "ready"})
				if err != nil || i.Eligible || i.Incomplete != tc.incomplete || i.SkipReason == "" {
					t.Fatalf("%s: %+v %v", f["issues/2"], i, err)
				}
			}
		})
	}
}

func TestIncompleteReads(t *testing.T) {
	for _, body := range []string{"timeout", "limit", "incomplete", "null", "[", "[" + fixtureIssue + "]"} {
		t.Run(body[:1], func(t *testing.T) {
			f := responses()
			f["issues:2"] = body
			r := f.reader(t)
			r.client.Timeout = 200 * time.Millisecond
			got, err := r.PollIssues(t.Context(), []string{"implement", "ready"})
			if err == nil || got != nil || strings.Contains(err.Error(), "test-secret") {
				t.Fatalf("%+v %v", got, err)
			}
		})
	}
}

func TestAssignmentOrder(t *testing.T) {
	for _, tc := range []struct {
		name, day string
		eligible  bool
	}{
		{"older removal", "2026-10-01", true},
		{"simultaneous removal", "2026-11-01", false},
		{"later removal", "2026-11-02", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := responses()
			removal := strings.NewReplacer("assigned to", "unassigned", "2026-11-01", tc.day, `"id":8`, `"id":12`).Replace(fixtureNote)
			f["issues/2/notes"] = "[" + removal + "]"
			f["issues/2/notes:2"] = "[" + fixtureNote + "]"
			i, err := f.reader(t).RecheckIssue(t.Context(), 2, []string{"implement"})
			if err != nil || i.Eligible != tc.eligible {
				t.Fatalf("%+v %v", i, err)
			}
		})
	}
}

func TestLabelRemoval(t *testing.T) {
	f := responses()
	removal := strings.NewReplacer("add", "remove", "2026-11-01", "2026-11-02", `"id":9`, `"id":12`).Replace(fixtureLabel)
	f["issues/2/resource_label_events"] = "[" + removal + "]"
	i, err := f.reader(t).RecheckIssue(t.Context(), 2, []string{"implement"})
	if err != nil || i.Eligible || i.Incomplete || i.SkipReason == "" {
		t.Fatalf("%+v %v", i, err)
	}
}

func TestMissingMemberSkipsOnlyAffectedIssue(t *testing.T) {
	for _, actor := range []string{"5", "6"} {
		t.Run(actor, func(t *testing.T) {
			f := responses()
			f["members/all/"+actor] = "missing"
			f["issues:2"] = strings.NewReplacer(`"id":42`, `"id":41`, `"iid":2`, `"iid":1`).Replace(f["issues"])
			f["issues/1/notes"] = strings.ReplaceAll(f["issues/2/notes"], `"id":5`, `"id":8`)
			f["issues/1/resource_label_events"] = strings.NewReplacer("42", "41", `"id":6`, `"id":8`).Replace(f["issues/2/resource_label_events"])
			f["members/all/8"] = `{"id":8,"access_level":30,"state":"active"}`
			issues, err := f.reader(t).PollIssues(t.Context(), []string{"implement"})
			if err != nil || len(issues) != 2 || issues[0].Eligible || issues[0].SkipReason == "" || issues[0].Body != "" || !issues[1].Eligible || issues[1].Number != 1 {
				t.Fatalf("%+v %v", issues, err)
			}
		})
	}
}

func TestFatalPollReads(t *testing.T) {
	for key, body := range map[string]string{"members/all/5": "limit", "members/all/6": "[", "issues/2/notes": "missing"} {
		t.Run(key, func(t *testing.T) {
			f := responses()
			f[key] = body
			issues, err := f.reader(t).PollIssues(t.Context(), []string{"implement"})
			if err == nil || issues != nil {
				t.Fatalf("%+v %v", issues, err)
			}
		})
	}
}

func TestAssignmentNoteReplays(t *testing.T) {
	comment := strings.Replace(fixtureNote, "true", "false", 1)
	unrelated := strings.Replace(fixtureNote, "assigned to @alex", "changed the title", 1)
	for _, tc := range []struct {
		name, first, second string
		eligible            bool
	}{
		{"comment first", comment, fixtureNote, false},
		{"comment last", fixtureNote, comment, false},
		{"unrelated system note first", unrelated, fixtureNote, false},
		{"unrelated system note last", fixtureNote, unrelated, false},
		{"identical replay", fixtureNote, fixtureNote, true},
		{"distinct comment", fixtureNote, strings.Replace(comment, `"id":8`, `"id":12`, 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := responses()
			f["issues/2/notes"] = "[" + tc.first + "]"
			f["issues/2/notes:2"] = "[" + tc.second + "]"
			i, err := f.reader(t).RecheckIssue(t.Context(), 2, []string{"implement"})
			if err != nil || i.Eligible != tc.eligible || !tc.eligible && (i.SkipReason == "" || i.Body != "") {
				t.Fatalf("%+v %v", i, err)
			}
		})
	}
}

func TestHTTPReaderConsentAndRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("forwarded request to another port")
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Private-Token") != "synthetic" {
			t.Error("missing reader credential")
		}
		if strings.HasSuffix(r.URL.Path, "/redirect") {
			http.Redirect(w, r, target.URL, http.StatusFound)
			return
		}
		_, _ = fmt.Fprint(w, "{}")
	}))
	defer source.Close()
	b := Binding{Project: Project{Host: source.URL, Repository: "team/demo", Owner: "alex", AllowAdvertisedOriginMismatch: true}, Role: "Coder", ProjectID: 1, OwnerID: 2, Bot: Bot{ID: 3}}
	if _, err := NewReader(b, "synthetic"); err == nil {
		t.Fatal("proxy policy authorized HTTP")
	}
	b.AllowHTTP = true
	reader, err := NewReader(b, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.get(t.Context(), "issues", new(any)); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.get(t.Context(), "redirect", new(any)); err == nil {
		t.Fatal("accepted redirect")
	}
}

func TestVerifyAdvance(t *testing.T) {
	tip := strings.Repeat("b", 40)
	for _, base := range []string{fixtureSHA, tip, strings.Repeat("c", 40), "", "limit"} {
		body := fmt.Sprintf(`{"id":%q}`, base)
		if base == "limit" {
			body = base
		}
		reader := fixtures{"repository/merge_base": body}.reader(t)
		if err := reader.VerifyAdvance(t.Context(), fixtureSHA, tip); (err == nil) != (base == fixtureSHA) {
			t.Fatal(base, err)
		}
	}
}

func TestIncompleteLabelHistoryAfterRemoval(t *testing.T) {
	removal := strings.NewReplacer("add", "remove", "2026-11-01", "2026-11-02", `"id":9`, `"id":12`).Replace(fixtureLabel)
	readd := strings.NewReplacer("2026-11-01", "2026-11-03", `"id":9`, `"id":13`).Replace(fixtureLabel)
	for _, bad := range []string{"{}", strings.Replace(removal, "remove", "add", 1)} {
		f := responses()
		f["issues/2/resource_label_events"] = "[" + removal + "," + bad + "," + readd + "]"
		i, err := f.reader(t).RecheckIssue(t.Context(), 2, []string{"implement"})
		if err != nil || i.Eligible || !i.Incomplete {
			t.Fatal(i, err)
		}
	}
}

func TestMergeByRegisteredCoder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		personal bool
		humans   string
		want     string
	}{
		{"personal owner", true, `[{"id":7,"username":"alex"}]`, "User"},
		{"different ID", true, `[{"id":8,"username":"alex"}]`, ""},
		{"unverified", true, "[]", ""},
		{"bot", false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Error("unexpected write")
				}
				switch r.URL.Path {
				case "/api/v4/projects/1/merge_requests/3":
					_, _ = fmt.Fprint(w, strings.NewReplacer(`"id":4}`, `"id":7}`, `"state":"opened"`, `"state":"merged","merge_user":{"id":7,"username":"alex"}`).Replace(fixtureMR))
				case "/api/v4/projects/1/issues/2":
					_, _ = fmt.Fprint(w, fixtureIssue)
				case "/api/v4/users":
					if !tc.personal || r.URL.Query().Get("humans") != "true" || r.URL.Query().Get("username") != "alex" {
						t.Error("unexpected account lookup")
					}
					_, _ = fmt.Fprint(w, tc.humans)
				default:
					t.Error(r.URL.Path)
				}
			}))
			defer server.Close()
			b := Binding{Project: Project{Host: server.URL, Repository: "team/project", Owner: "alex", Personal: tc.personal}, ProjectID: 1, OwnerID: 7, Role: "Coder", Bot: Bot{ID: 7}}
			if !tc.personal {
				b.OwnerID = 8
				b.Owner = "other"
			}
			r, err := NewReader(b, "fixture")
			if err != nil {
				t.Fatal(err)
			}
			r.client.Transport = server.Client().Transport
			rev, _, err := r.Revision(t.Context(), PullRequest{Number: 3, Target: "release", Branch: "fix/2", HeadSHA: fixtureSHA}, 2, 0)
			if err != nil || !rev.Merged || rev.MergedByType != tc.want {
				t.Fatal(rev, err)
			}
		})
	}
}
