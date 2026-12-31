package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
)

const openIssue = `{"id":7,"number":42,"updated_at":"2026-01-04T00:00:00Z","state":"open","assignees":[{"id":1}],"labels":[{"name":"batonic::implement"},{"name":"Ready"}],"title":"private title","body":"private body"}`
const assigned = `{"event":"assigned","id":1,"created_at":"2026-01-01T00:00:00Z","assignee":{"id":1},"actor":{"id":11,"login":"alex"}}`
const labeled = `{"event":"labeled","id":2,"created_at":"2026-01-02T00:00:00Z","label":{"name":"batonic::implement"},"actor":{"id":12,"login":"sam"}}`
const ready = `{"event":"labeled","id":3,"created_at":"2026-01-03T00:00:00Z","label":{"name":"ready"},"actor":{"id":13,"login":"lee"}}`
const events = assigned + "," + labeled + "," + ready

func pollSource(t *testing.T, handler http.HandlerFunc) *TokenSource {
	s := &TokenSource{binding: testBinding(Coder), gate: make(chan struct{}, 1), now: time.Now, poller: credential{"read-only", time.Now().Add(time.Hour)}}
	s.api = mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer read-only" {
			t.Error("unexpected write or permission scope")
		}
		if r.URL.Path == "/repos/org/repo" {
			_, _ = fmt.Fprint(w, `{"id":5,"full_name":"org/repo","default_branch":"main"}`)
			return
		}
		handler(w, r)
	})
	return s
}

func TestPollAndRecheck(t *testing.T) {
	labels := []string{"batonic::implement", "ready"}
	permission := "write"
	issue := openIssue
	var permissions int
	s := pollSource(t, func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		switch r.URL.Path {
		case "/repos/org/repo/issues":
			if r.URL.Query().Get("state") != "open" {
				t.Error("expected open issues")
			}
			if page == "1" {
				w.Header().Set("Link", `<https://api.github.com/repositories/5/issues?page=2>; rel="next", <https://api.github.com/repositories/5/issues?page=2>; rel="last"`)
				_, _ = fmt.Fprint(w, `[{"number":1,"pull_request":{}},{"number":2,"state":"closed"}]`)
			} else {
				_, _ = fmt.Fprintf(w, "[%s]", issue)
			}
		case "/repos/org/repo/issues/42":
			_, _ = fmt.Fprint(w, issue)
		case "/repos/org/repo/issues/42/timeline":
			if page == "1" {
				w.Header().Set("Link", `<https://api.github.com/repos/org/repo/issues/42/timeline?page=2>; rel="next"`)
				_, _ = fmt.Fprintf(w, `[{"event":"closed"},{"event":"reopened"},{"event":"commented"},%s, %s]`, assigned, labeled)
			} else {
				_, _ = fmt.Fprintf(w, `[%s,{"event":"unlabeled","id":4,"created_at":"2026-01-03T00:01:00Z","label":{"name":"ready"}},{"event":"labeled","id":5,"created_at":"2026-01-03T00:01:00Z","label":{"name":"ready"},"actor":{"id":14,"login":"new"}}]`, ready)
			}
		case "/repos/org/repo/collaborators/alex/permission":
			permissions++
			_, _ = fmt.Fprint(w, `{"user":{"id":11,"login":"alex"},"permission":"admin"}`)
		case "/repos/org/repo/collaborators/sam/permission":
			permissions++
			_, _ = fmt.Fprint(w, `{"user":{"id":12,"login":"sam"},"permission":"write","role_name":"maintain"}`)
		case "/repos/org/repo/collaborators/new/permission":
			permissions++
			_, _ = fmt.Fprintf(w, `{"user":{"id":14,"login":"new"},"permission":%q}`, permission)
		default:
			t.Fatalf("unexpected endpoint %s", r.URL.Path)
		}
	})
	list, err := s.PollIssues(t.Context(), "org/repo", labels)
	if err != nil || len(list) != 2 || list[0].Eligible || list[0].SkipReason == "" || permissions != 3 {
		t.Fatalf("poll: %v %v", list, err)
	}
	v := list[1]
	if !v.Eligible || v.SkipReason != "" || v.UpdatedAt.IsZero() || v.ID != 7 || v.Number != 42 || v.Title != "private title" || v.Body != "private body" {
		t.Fatal("missing eligible issue snapshot")
	}
	issue = strings.Replace(openIssue, "2026-01-04", "2026-01-05", 1)
	updated, err := s.RecheckIssue(t.Context(), "org/repo", 42, labels)
	if err != nil || !updated.Eligible || !updated.UpdatedAt.After(v.UpdatedAt) || permissions != 6 {
		t.Fatalf("recheck: %v", err)
	}
	permission = "read"
	result, err := s.RecheckIssue(t.Context(), "org/repo", 42, labels)
	if err != nil || result.Eligible || !strings.Contains(result.SkipReason, "label") || result.Body != "" {
		t.Fatal("failed to recheck current permission")
	}
}

func TestRejectInvalidEvidence(t *testing.T) {
	for _, tc := range []struct{ name, field, old, new, want string }{
		{"removed labels without assignees", "issue", openIssue, `{"id":7,"number":42,"state":"open","updated_at":"2026-01-04T00:00:00Z","labels":[]}`, "label"},
		{"removed assignees without labels", "issue", openIssue, `{"id":7,"number":42,"state":"open","updated_at":"2026-01-04T00:00:00Z","assignees":[]}`, "sole"},
		{"removed labels without timestamp", "issue", openIssue, `{"id":7,"number":42,"state":"open","labels":[]}`, "label"},
		{"omitted assignees", "issue", `"assignees"`, `"omitted"`, "sole"},
		{"omitted labels", "issue", `"labels"`, `"omitted"`, "missing"},
		{"multiple assignees", "issue", `{"id":1}`, `{"id":1},{"id":2}`, "sole"},
		{"not owner", "issue", `{"id":1}`, `{"id":2}`, "sole"},
		{"missing label", "issue", "Ready", "later", "missing"},
		{"pull request", "issue", `"state":"open"`, `"state":"open","pull_request":{}`, "open"},
		{"no assignment", "timeline", assigned + ",", "", "assignment"},
		{"wrong target", "timeline", `"assignee":{"id":1}`, `"assignee":{"id":9}`, "assignment"},
		{"unassigned", "timeline", "assigned", "unassigned", "assignment"},
		{"removed label without assignment evidence", "timeline", events, strings.Replace(labeled, "labeled", "unlabeled", 1) + "," + ready, "label"},
		{"removed label without other actor", "timeline", events, assigned + "," + strings.Replace(labeled, `"id":12`, `"id":0`, 1) + "," + strings.Replace(ready, "labeled", "unlabeled", 1), "label"},
		{"unassigned without label evidence", "timeline", events, strings.Replace(assigned, "assigned", "unassigned", 1), "assignment"},
		{"removed label", "timeline", `"labeled"`, `"unlabeled"`, "label"},
		{"latest removal", "timeline", ready, ready + `,{"event":"unlabeled","label":{"name":"Ready"},"id":4,"created_at":"2026-01-04T00:00:00Z"}`, "label"},
		{"actor missing", "timeline", `"id":11`, `"id":0`, "assignment"},
		{"late page", "timeline", events, ready + "," + assigned + "," + labeled, "timeline"},
		{"missing label evidence", "timeline", "," + ready, "", "label"},
		{"permission revoked", "permission", "write", "read", "permission"},
		{"different actor ID", "permission", `"id":11`, `"id":15`, "permission"},
		{"different login", "permission", "alex", "other", "permission"},
		{"wrong label actor", "timeline", `"id":12`, `"id":19`, "label"},
		{"new assigner unauthorized", "timeline", ready, ready + `,{"event":"assigned","id":4,"created_at":"2026-01-04T00:00:00Z","assignee":{"id":1},"actor":{"id":19,"login":"other"}}`, "assignment actor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{"issue": openIssue, "timeline": "[" + events + "]", "permission": `{"user":{"id":11,"login":"alex"},"permission":"write"}`}
			values[tc.field] = strings.Replace(values[tc.field], tc.old, tc.new, 1)
			s := pollSource(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/org/repo/issues/42":
					_, _ = fmt.Fprint(w, values["issue"])
				case "/repos/org/repo/issues/42/timeline":
					_, _ = fmt.Fprint(w, values["timeline"])
				case "/repos/org/repo/collaborators/alex/permission":
					_, _ = fmt.Fprint(w, values["permission"])
				case "/repos/org/repo/collaborators/sam/permission":
					_, _ = fmt.Fprint(w, `{"user":{"id":12,"login":"sam"},"permission":"maintain"}`)
				case "/repos/org/repo/collaborators/lee/permission":
					_, _ = fmt.Fprint(w, `{"user":{"id":13,"login":"lee"},"permission":"write"}`)
				default:
					http.Error(w, "private error", http.StatusForbidden)
				}
			})
			v, err := s.RecheckIssue(t.Context(), "org/repo", 42, []string{"batonic::implement", "ready"})
			incomplete := strings.HasPrefix(tc.name, "omitted") || tc.name == "no assignment" || tc.name == "wrong target" || tc.name == "actor missing" || tc.name == "late page" || tc.name == "missing label evidence"
			if err != nil || v.Incomplete != incomplete || v.Eligible || !strings.Contains(v.SkipReason, tc.want) || v.Body != "" || v.Title != "" || strings.Contains(v.SkipReason, "private") {
				t.Fatalf("reason %q, err %v", v.SkipReason, err)
			}
		})
	}
}

func TestIssuePageFailures(t *testing.T) {
	for _, link := range []string{`<https://attacker.test/repos/org/repo/issues?page=2>; rel="next"`, `<https://api.github.com/repositories/77/issues?page=2>; rel="next"`, `<https://api.github.com/repos/org/repo/issues?page=1>; rel="next"`, `<https://api.github.com/repos/org/repo/issues?page=3>; rel="last"`, `<https://api.github.com/repos/org/repo/issues?page=2>; rel="next"`} {
		s := pollSource(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "1" {
				w.Header().Set("Link", link)
				_, _ = fmt.Fprint(w, `[{"number":1}]`)
			} else {
				http.Error(w, "private error", http.StatusServiceUnavailable)
			}
		})
		list, err := s.PollIssues(t.Context(), "org/repo", []string{"ready"})
		if err == nil || strings.Contains(err.Error(), "private") || len(list) > 0 {
			t.Fatal("returned partial poll")
		}
	}
	s := pollSource(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "":
			_, _ = fmt.Fprint(w, openIssue)
		case "1":
			w.Header().Set("Link", `<https://api.github.com/repos/org/repo/issues/42/timeline?page=2>; rel="next"`)
			_, _ = fmt.Fprintf(w, "[%s]", events)
		default:
			http.Error(w, "private error", http.StatusInternalServerError)
		}
	})
	v, err := s.RecheckIssue(t.Context(), "org/repo", 42, []string{"ready"})
	if !errors.Is(err, platform.ErrTransient) || v.Eligible {
		t.Fatal("accepted partial timeline")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.PollIssues(ctx, "org/repo", []string{"ready"}); !errors.Is(err, context.Canceled) {
		t.Fatal("lost cancellation")
	}
}

func TestBranchSHA(t *testing.T) {
	sha := strings.Repeat("a", 40)
	name := "release/test"
	s := pollSource(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/repos/org/repo/branches/release%2Ftest" {
			t.Fatalf("branch path %q", r.URL.EscapedPath())
		}
		_, _ = fmt.Fprintf(w, `{"name":%q,"commit":{"sha":%q}}`, name, sha)
	})
	if got, err := s.BranchSHA(t.Context(), "org/repo", name); err != nil || got != sha {
		t.Fatalf("head: %q %v", got, err)
	}
	name = "other"
	if _, err := s.BranchSHA(t.Context(), "org/repo", "release/test"); err == nil {
		t.Fatal("accepted a different branch")
	}
}
