package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const workspaceSHA = "0123456789abcdef0123456789abcdef01234567"

const pullFixture = `{
  "number":7,"state":"OPEN","body":"Closes #42",
  "headRefName":"work","baseRefName":"main",
  "headRefOid":"` + workspaceSHA + `","headRef":{"target":{"oid":"` + workspaceSHA + `"}},
  "headRepository":{"databaseId":5},"baseRepository":{"databaseId":5},
  "author":{"__typename":"Bot","databaseId":3},
  "closingIssuesReferences":{"nodes":[{"number":42,"repository":{"databaseId":5}}],"pageInfo":{"hasNextPage":false}}
}`

func pullPage(nodes, cursor string) string {
	return fmt.Sprintf(`{"data":{"repository":{"databaseId":5,"nameWithOwner":"test/project","defaultBranchRef":{"name":"main"},
	"pullRequests":{"nodes":[%s],"pageInfo":{"hasNextPage":%t,"endCursor":%q}}}}}`, nodes, cursor != "", cursor)
}

func pullSource(t *testing.T, responses ...string) *TokenSource {
	t.Helper()
	s := &TokenSource{binding: testBinding(Coder), gate: make(chan struct{}, 1), now: time.Now,
		poller: credential{token: "polling-only", expires: time.Now().Add(time.Hour)}}
	s.api = mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer polling-only" {
			t.Fatal("unexpected token")
		}
		if r.Method == http.MethodGet && r.URL.Path == "/repos/test/project/compare/"+strings.Repeat("c", 40)+"..."+workspaceSHA && len(responses) > 0 {
			_, _ = fmt.Fprint(w, responses[0])
			responses = responses[1:]
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/graphql" {
			t.Fatal("expected a read-only GraphQL request")
		}
		var req struct {
			Query     string
			Variables struct {
				Owner, Name, Cursor, After, Branch string
				AfterClosing, AfterMentions        string
				Closing, Mentions                  bool
				Number                             int
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		v := req.Variables
		if v.Owner != "test" || v.Name != "project" {
			t.Fatal("wrong repository")
		}
		switch req.Query {
		case fetchLinks:
			if v.Number != 42 || !v.Closing && !v.Mentions || strings.Contains(req.Query, "pullRequests(states: [MERGED]") {
				t.Fatal("expected issue-scoped fetch evidence")
			}
			if v.AfterClosing != "" || v.AfterMentions != "" {
				if v.Closing != (v.AfterClosing == "next-closing") || v.Mentions != (v.AfterMentions == "next-mentions") {
					t.Fatal("wrong fetch cursors")
				}
			} else if !v.Closing || !v.Mentions {
				t.Fatal("missing initial fetch connection")
			}
		case listPulls, listHistory:
			if req.Query == listHistory && (v.Branch != "work" || !strings.Contains(req.Query, "[MERGED, CLOSED]")) {
				t.Fatal("missing closed branch history")
			}
			if v.After != "" && v.After != "next-pulls" {
				t.Fatal("wrong PR cursor")
			}
		case dependencyChanges:
			if v.Number != 42 || v.After != "" && v.After != "next-pulls" {
				t.Fatal("wrong dependency request")
			}
		case moreLinks:
			if v.Number != 7 || v.Cursor != "next-links" || v.After != "" {
				t.Fatal("wrong issue link pagination")
			}
		default:
			t.Fatal("unexpected GraphQL operation")
		}
		if len(responses) == 0 {
			t.Fatal("unexpected request")
		}
		_, _ = fmt.Fprint(w, responses[0])
		responses = responses[1:]
	})
	t.Cleanup(func() {
		if len(responses) > 0 {
			t.Errorf("missed %d responses", len(responses))
		}
	})
	return s
}

func TestDiscoverPullRequest(t *testing.T) {
	other := strings.NewReplacer(`"number":7`, `"number":8`, `"work"`, `"other"`, `#42`, `#420`, `"number":42`, `"number":420`).Replace(pullFixture)
	noLink := strings.Replace(pullFixture, `"number":42`, `"number":99`, 1)
	release := strings.Replace(noLink, `"baseRefName":"main"`, `"baseRefName":"release"`, 1)
	for _, tc := range []struct {
		name, nodes, target         string
		preflight, found, uncertain bool
	}{
		{"default", strings.Replace(pullFixture, "Closes #42", "", 1), "main", false, true, false},
		{"other target", release, "release", false, true, false},
		{"none", "", "main", false, false, false},
		{"unrelated", other, "main", false, false, false},
		{"unrelated fork with same branch", strings.NewReplacer(`"headRepository":{"databaseId":5}`, `"headRepository":{"databaseId":6}`, `"other"`, `"work"`).Replace(other), "main", false, false, false},
		{"preflight clear", other, "main", true, false, false},
		{"preflight linked", pullFixture, "main", true, false, true},
		{"preflight body", release, "release", true, false, true},
		{"same evidence twice", pullFixture + "," + pullFixture, "main", false, true, false},
		{"two candidates", pullFixture + "," + strings.Replace(pullFixture, `"number":7`, `"number":8`, 1), "main", false, false, true},
		{"missing link and repository", strings.NewReplacer(`"headRepository"`, `"deletedRepo"`, `"Closes #42"`, `""`).Replace(noLink), "main", false, false, true},
		{"missing closing link", noLink, "main", false, false, true},
		{"wrong issue repository", strings.Replace(pullFixture, `"repository":{"databaseId":5}`, `"repository":{"databaseId":9}`, 1), "main", false, false, true},
		{"missing explicit reference", strings.Replace(release, "Closes #42", "", 1), "release", false, false, true},
		{"fork", strings.Replace(pullFixture, `"headRepository":{"databaseId":5}`, `"headRepository":{"databaseId":6}`, 1), "main", false, false, true},
		{"wrong base repository", strings.Replace(pullFixture, `"baseRepository":{"databaseId":5}`, `"baseRepository":{"databaseId":6}`, 1), "main", false, false, true},
		{"different Coder", strings.Replace(pullFixture, `"databaseId":3`, `"databaseId":9`, 1), "main", false, false, true},
		{"human", strings.Replace(pullFixture, "Bot", "User", 1), "main", false, false, true},
		{"target mismatch", pullFixture, "release", false, false, true},
		{"different branch", strings.Replace(pullFixture, `"work"`, `"other"`, 1), "main", false, false, true},
		{"stale SHA", strings.Replace(pullFixture, workspaceSHA, strings.Repeat("a", 40), 1), "main", false, false, true},
		{"deleted head", strings.Replace(pullFixture, `"headRef"`, `"deletedHead"`, 1), "main", false, false, true},
		{"missing links", strings.Replace(pullFixture, "closingIssuesReferences", "unavailable", 1), "main", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pullSource(t, pullPage(tc.nodes, ""))
			branch, sha := "work", workspaceSHA
			if tc.preflight {
				branch, sha = "", ""
			}
			p, err := s.DiscoverPullRequest(t.Context(), "test/project", 42, tc.target, branch, sha)
			if (p != nil) != tc.found || (err != nil) != tc.uncertain || errors.Is(err, ErrPullRequestUncertain) != tc.uncertain {
				t.Fatalf("PR=%v, err=%v", p, err)
			}
			if p != nil && *p != (PullRequest{Number: 7, Branch: "work", Target: tc.target, HeadSHA: workspaceSHA}) {
				t.Fatalf("wrong evidence: %v", p)
			}
		})
	}
}

func TestPullPagination(t *testing.T) {
	first := strings.NewReplacer(`"number":42`, `"number":9`, `"hasNextPage":false`, `"hasNextPage":true,"endCursor":"next-links"`).Replace(pullFixture)
	next := `{"data":{"repository":{"databaseId":5,"nameWithOwner":"test/project","defaultBranchRef":{"name":"main"},"pullRequest":` + pullFixture + `}}}`
	for _, tc := range []struct {
		name  string
		pages []string
		ok    bool
	}{
		{"both cursors", []string{pullPage(first, "next-pulls"), next, pullPage(pullFixture, "")}, true},
		{"changing head", []string{pullPage(first, ""), strings.Replace(next, workspaceSHA, "stale", 1)}, false},
		{"repeated cursor", []string{pullPage(pullFixture, "next-pulls"), pullPage(pullFixture, "next-pulls")}, false},
		{"second candidate", []string{pullPage(pullFixture, "next-pulls"), pullPage(strings.Replace(pullFixture, `"number":7`, `"number":9`, 1), "")}, false},
		{"incomplete page", []string{pullPage(pullFixture, "next-pulls"), `{"data":{}}`}, false},
		{"partial errors", []string{strings.Replace(pullPage(pullFixture, ""), `"data":`, `"errors":[{"message":"private-token"}],"data":`, 1)}, false},
		{"changed repo", []string{strings.Replace(pullPage("", ""), `"databaseId":5`, `"databaseId":6`, 1)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := pullSource(t, tc.pages...).DiscoverPullRequest(t.Context(), "test/project", 42, "main", "work", workspaceSHA)
			if (p != nil) != tc.ok || (err == nil) != tc.ok || err != nil && strings.Contains(err.Error(), "private-token") {
				t.Fatalf("PR=%v, err=%v", p, err)
			}
		})
	}
}

func TestIssueReference(t *testing.T) {
	re := issueReference("test/project", 42)
	for _, s := range []string{"修复：#42。", "Closes #42", "Refs test/PROJECT#42.", "[issue](https://github.com/test/project/issues/42)"} {
		if !re.MatchString(s) {
			t.Errorf("missed reference %q", s)
		}
	}
	for _, s := range []string{"#420", "foreign/project#42", "test/other#42", "https://github.com/foreign/project/issues/42", "#42a", "https://other.example/#42"} {
		if re.MatchString(s) {
			t.Errorf("unexpected reference %q", s)
		}
	}
}

func TestPullQueryRejection(t *testing.T) {
	s := pullSource(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.DiscoverPullRequest(ctx, "test/project", 42, "main", "work", workspaceSHA); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, input := range []struct{ branch, sha string }{{"work", ""}, {"", workspaceSHA}, {"work", "abcd"}, {"main", workspaceSHA}} {
		if _, err := s.DiscoverPullRequest(t.Context(), "test/project", 42, "main", input.branch, input.sha); err == nil {
			t.Fatal("accepted invalid workspace")
		}
	}
	s.binding.Role = Reviewer
	if _, err := s.DiscoverPullRequest(t.Context(), "test/project", 42, "main", "work", workspaceSHA); err == nil {
		t.Fatal("accepted Reviewer binding")
	}
}

func TestRecoverMergedPull(t *testing.T) {
	merged := strings.NewReplacer("OPEN", "MERGED", `"headRef"`, `"deleted"`).Replace(pullFixture)
	s := pullSource(t, pullPage("", ""), pullPage(merged, ""))
	pr, err := s.RecoverPullRequest(t.Context(), "test/project", 42, "main", "work", workspaceSHA)
	if err != nil || pr == nil || pr.Number != 7 {
		t.Fatal(pr, err)
	}
}

func TestFetchTargetMerges(t *testing.T) {
	tip := strings.Repeat("b", 40)
	merged := strings.NewReplacer(`"OPEN"`, `"MERGED"`, `"main"`, `"release"`, `"number":7`, `"number":7,"mergeCommit":{"oid":"`+tip+`"}`).Replace(pullFixture)
	explicit := strings.Replace(merged, `"number":42`, `"number":99`, 1)
	other := strings.NewReplacer("#42", "#420", `"number":7`, `"number":8`).Replace(explicit)
	empty := pullPage("", "")
	commit := strings.Repeat("c", 40)
	page := func(closing, mention string, moreClosing, moreMentions bool) string {
		if mention != "" {
			mention = `{"source":{"__typename":"PullRequest",` + strings.TrimPrefix(mention, "{") + "}"
		}
		return fmt.Sprintf(`{"data":{"repository":{"databaseId":5,"nameWithOwner":"test/project","defaultBranchRef":{"name":"main"},
			"fetchIssue":{"number":42,"fullDatabaseId":"987",
			"closing":{"nodes":[%s],"pageInfo":{"hasNextPage":%t,"endCursor":"next-closing"}},
			"mentions":{"nodes":[%s],"pageInfo":{"hasNextPage":%t,"endCursor":"next-mentions"}}}}}}`, closing, moreClosing, mention, moreMentions)
	}
	mentions := func(node string) string { return page("", node, false, false) }
	old := strings.Replace(explicit, tip, commit, 1)
	intermediate := mentions(old)
	ancestor := fmt.Sprintf(`{"status":"ahead","ahead_by":2,"behind_by":0,"base_commit":{"sha":%q},"merge_base_commit":{"sha":%q}}`, commit, commit)
	for _, tc := range []struct {
		name  string
		pages []string
		ok    bool
	}{
		{"no issue links", []string{mentions("")}, true},
		{"unrelated", []string{mentions(other)}, true},
		{"other target", []string{mentions(strings.Replace(explicit, "release", "other", 1))}, true},
		{"older ancestor", []string{intermediate, ancestor}, true},
		{"one comparison for both links", []string{page(old, old, false, false), ancestor}, true},
		{"conflicting merge evidence", []string{page(old, strings.Replace(old, commit, workspaceSHA, 1), false, false), ancestor}, false},
		{"merged before another advance", []string{intermediate, `{"status":"behind","behind_by":1,"ahead_by":0}`}, false},
		{"before backoff", []string{mentions(strings.Replace(explicit, tip, workspaceSHA, 1))}, true},
		{"release reference on second page", []string{page("", other, false, true), mentions(explicit)}, false},
		{"native link", []string{page(strings.Replace(merged, "Closes #42", "", 1), "", false, false)}, false},
		{"missing merge commit", []string{mentions(strings.Replace(explicit, tip, "", 1))}, false},
		{"native link on second page", []string{page(strings.Replace(merged, tip, workspaceSHA, 1), "", true, false), page(merged, "", false, false)}, false},
		{"missing closing pagination", []string{strings.Replace(mentions(""), "hasNextPage", "missing", 1)}, false},
		{"missing mentions", []string{strings.Replace(mentions(""), "mentions", "missing", 1)}, false},
		{"missing source", []string{strings.Replace(mentions(other), "source", "missing", 1)}, false},
		{"missing body", []string{strings.Replace(mentions(other), "body", "missing", 1)}, false},
		{"changed issue", []string{page("", other, false, true), strings.Replace(mentions(""), "987", "988", 1)}, false},
		{"repeated cursor", []string{page("", other, false, true), page("", other, false, true)}, false},
		{"partial result", []string{`{"errors":[{}]}`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pullSource(t, append([]string{empty}, tc.pages...)...)
			err := s.CheckFetchWork(t.Context(), "test/project", 42, "release", workspaceSHA, tip)
			if (err == nil) != tc.ok {
				t.Fatal(err)
			}
		})
	}
	for _, body := range []string{"Related to #42", "Closes #42"} {
		node := strings.NewReplacer("release", "main", "Closes #42", body).Replace(explicit)
		s := pullSource(t, empty, mentions(node))
		err := s.CheckFetchWork(t.Context(), "test/project", 42, "main", workspaceSHA, tip)
		if (err == nil) != (body == "Related to #42") {
			t.Fatal(body, err)
		}
	}
	s := pullSource(t, empty)
	if err := s.CheckFetchWork(t.Context(), "test/project", 42, "release", workspaceSHA, workspaceSHA); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultTargetMentions(t *testing.T) {
	// Model #172 and #175. The native links point to the issues they
	// close, while the bodies also describe work tracked elsewhere.
	other := func(number, closes int, body string) string {
		return strings.NewReplacer(
			`"number":7`, fmt.Sprintf(`"number":%d`, number),
			`"work"`, fmt.Sprintf(`"other-%d"`, number),
			`"number":42`, fmt.Sprintf(`"number":%d`, closes),
			`"Closes #42"`, fmt.Sprintf("%q", body),
		).Replace(pullFixture)
	}
	mentions := other(172, 169, "Closes #169\n\nLive retry remains in #157. Scheduling remains in #158.") + "," + other(175, 163, "Closes #163\n\nNo live handler for retry or continuation (#157).")
	for _, issue := range []int64{157, 158} {
		s := pullSource(t, pullPage(mentions, ""), pullPage(mentions, ""), pullPage("", ""))
		if pr, err := s.DiscoverPullRequest(t.Context(), "test/project", issue, "main", "", ""); err != nil || pr != nil {
			t.Fatal("preflight", issue, pr, err)
		}
		if pr, err := s.RecoverPullRequest(t.Context(), "test/project", issue, "main", "work", workspaceSHA); err != nil || pr != nil {
			t.Fatal("recovery", issue, pr, err)
		}
	}
	matched := strings.ReplaceAll(pullFixture, "42", "157")
	s := pullSource(t, pullPage(mentions, "next-pulls"), pullPage(matched, ""))
	if pr, err := s.RecoverPullRequest(t.Context(), "test/project", 157, "main", "work", workspaceSHA); err != nil || pr == nil || pr.Number != 7 {
		t.Fatal(pr, err)
	}
}

func TestDefaultTargetUncertainReferences(t *testing.T) {
	other := strings.NewReplacer(`"work"`, `"other"`, `"number":42`, `"number":169`, `Closes #42`, `See #42`).Replace(pullFixture)
	for _, tc := range []struct{ name, node, target string }{
		{"same branch", strings.Replace(other, `"other"`, `"work"`, 1), "main"},
		{"native closing link", strings.Replace(other, `"number":169`, `"number":42`, 1), "main"},
		{"missing native data", strings.Replace(other, "closingIssuesReferences", "missing", 1), "main"},
		{"non-default candidate", strings.Replace(other, `"main"`, `"release"`, 1), "main"},
		{"non-default task", other, "release"},
		{"closing shorthand", strings.Replace(other, "See", "Closes", 1), "main"},
		{"qualified directive", strings.Replace(other, "See #42", "FIXED: test/project#42.", 1), "main"},
		{"URL directive", strings.Replace(other, "See #42", "Resolves https://github.com/test/project/issues/42", 1), "main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pullSource(t, pullPage(tc.node, ""))
			if pr, err := s.DiscoverPullRequest(t.Context(), "test/project", 42, tc.target, "work", workspaceSHA); pr != nil || !errors.Is(err, ErrPullRequestUncertain) {
				t.Fatal(pr, err)
			}
		})
	}
}

func TestClosingDirective(t *testing.T) {
	re := closingDirective("test/project", 42)
	for _, keyword := range []string{"close", "closes", "closed", "fix", "fixes", "fixed", "resolve", "resolves", "resolved"} {
		if !re.MatchString("Closes #169, " + keyword + " #42.") {
			t.Errorf("missed %s", keyword)
		}
	}
	for _, body := range []string{"See #42", "Closes #420", "Closes #169\n\nTracked in #42", "fixes another/project#42", "Resolves https://github.com/other/project/issues/42", "prefix #42", "unresolved #42"} {
		if re.MatchString(body) {
			t.Errorf("unexpected directive %q", body)
		}
	}
}

func TestRecoverClosedPull(t *testing.T) {
	for _, node := range []string{pullFixture, strings.Replace(pullFixture, `"headRef"`, `"deleted"`, 1)} {
		closed := strings.Replace(node, "OPEN", "CLOSED", 1)
		fork := strings.NewReplacer(`"number":7`, `"number":8`, `"headRepository":{"databaseId":5}`, `"headRepository":{"databaseId":9}`, "42", "99").Replace(closed)
		s := pullSource(t, pullPage("", ""), pullPage(fork, "next-pulls"), pullPage(closed, ""))
		if pr, err := s.RecoverPullRequest(t.Context(), "test/project", 42, "main", "work", workspaceSHA); pr != nil || !errors.Is(err, ErrPullRequestUncertain) {
			t.Fatal(pr, err)
		}
	}
}
