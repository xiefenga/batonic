package gitlab

import (
	"errors"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"
)

func TestClosingMergeRequest(t *testing.T) {
	f := responses()
	p, err := f.reader(t).DiscoverPullRequest(t.Context(), 2, "release", "fix/2", fixtureSHA)
	if err != nil || p == nil || *p != (PullRequest{Number: 3, Branch: "fix/2", Target: "release", HeadSHA: fixtureSHA}) {
		t.Fatalf("%+v %v", p, err)
	}
	for _, states := range [][2]string{{"merged", "opened"}, {"merged", "closed"}, {"closed", "opened"}, {"opened", "closed"}} {
		f := responses()
		f["merge_requests/3"] = strings.ReplaceAll(fixtureMR, "opened", states[0])
		f["issues/2"] = strings.ReplaceAll(fixtureIssue, "opened", states[1])
		delete(f, "repository/branches/fix/2")
		m, i, err := f.reader(t).States(t.Context(), *p, 2)
		if err != nil || m != states[0] || i != states[1] {
			t.Fatalf("%s %s %v", m, i, err)
		}
	}
}

func TestUncertainMergeRequest(t *testing.T) {
	for name, tc := range map[string]struct{ key, body string }{
		"plain reference":     {"issues/2/closed_by", "[]"},
		"missing reverse":     {"merge_requests/3/closes_issues", "[]"},
		"wrong issue project": {"merge_requests/3/closes_issues", `[{"project_id":2,"id":42,"iid":2}]`},
		"multiple matches":    {"issues/2/closed_by:2", "[" + strings.NewReplacer("43", "44", `"iid":3`, `"iid":4`).Replace(fixtureMR) + "]"},
		"partial page":        {"issues/2/related_merge_requests:2", "incomplete"},
		"rate limited":        {"merge_requests/3/closes_issues", "limit"},
		"wrong author":        {"merge_requests/3", strings.ReplaceAll(fixtureMR, `"id":4}`, `"id":5}`)},
		"fork":                {"merge_requests/3", strings.ReplaceAll(fixtureMR, "source_project_id\":1", "source_project_id\":9")},
		"other project":       {"merge_requests/3", strings.ReplaceAll(fixtureMR, "target_project_id\":1", "target_project_id\":9")},
		"wrong source":        {"merge_requests/3", strings.ReplaceAll(fixtureMR, "fix/2", "fix/3")},
		"wrong target":        {"merge_requests/3", strings.ReplaceAll(fixtureMR, "release", "main")},
		"stale MR":            {"merge_requests/3", strings.ReplaceAll(fixtureMR, fixtureSHA, strings.Repeat("a", 40))},
		"moved branch":        {"repository/branches/fix/2", `{"name":"fix/2","commit":{"id":"other"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			f := responses()
			f[tc.key] = tc.body
			p, err := f.reader(t).DiscoverPullRequest(t.Context(), 2, "release", "fix/2", fixtureSHA)
			if err == nil || p != nil {
				t.Fatalf("%+v %v", p, err)
			}
		})
	}
}

func TestPreflight(t *testing.T) {
	f := responses()
	if _, err := f.reader(t).DiscoverPullRequest(t.Context(), 2, "release", "", ""); err == nil {
		t.Fatal("ignored existing MR")
	}
	f["issues/2/closed_by"] = "[]"
	f["issues/2/related_merge_requests"] = "[]"
	r := f.reader(t)
	if p, err := r.DiscoverPullRequest(t.Context(), 2, "release", "", ""); err != nil || p != nil {
		t.Fatal(p, err)
	}
	if _, err := r.DiscoverPullRequest(t.Context(), 2, "release", "fix/2", fixtureSHA); err == nil {
		t.Fatal("ignored unlinked branch MR")
	}
}

func TestIncompleteStates(t *testing.T) {
	f := responses()
	f["merge_requests/3"] = strings.ReplaceAll(fixtureMR, "opened", "merged")
	f["issues/2"] = "null"
	m, i, err := f.reader(t).States(t.Context(), PullRequest{Number: 3, Branch: "fix/2", Target: "release", HeadSHA: fixtureSHA}, 2)
	if err == nil || m != "" || i != "" {
		t.Fatalf("%s %s %v", m, i, err)
	}
}

func TestRecoverMergedMR(t *testing.T) {
	f := responses()
	for _, key := range []string{"issues/2/closed_by", "issues/2/related_merge_requests", "merge_requests/3"} {
		f[key] = strings.ReplaceAll(f[key], "opened", "merged")
	}
	f["merge_requests"] = "[]"
	f["issues/2"] = strings.ReplaceAll(fixtureIssue, "opened", "closed")
	delete(f, "repository/branches/fix/2")
	pr, err := f.reader(t).RecoverPullRequest(t.Context(), 2, "release", "fix/2", fixtureSHA)
	if err != nil || pr == nil || pr.Number != 3 {
		t.Fatal(pr, err)
	}
}

func TestConflictEvidence(t *testing.T) {
	for _, field := range []string{"", `"has_conflicts":true,`, `"detailed_merge_status":"conflict",`} {
		f := responses()
		f["merge_requests/3"] = "{" + field + fixtureMR[1:]
		f["repository/branches/release"] = `{"name":"release","commit":{"id":"` + fixtureSHA + `"}}`
		r := f.reader(t)
		p := PullRequest{Number: 3, Target: "release", Branch: "fix/2", HeadSHA: fixtureSHA}
		v, _, err := r.Revision(t.Context(), p, 2, 8)
		if err != nil || v.IssueTitle != "task" || v.Conflict != (field != "") {
			t.Fatal(v, err)
		}
		if _, err := r.openRevision(t.Context(), p); (err != nil) != (field != "") {
			t.Fatal(err)
		}
	}
}

func TestRevokedTriggerDuringDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name, issue string
		revoked     bool
	}{
		{"eligible", fixtureIssue, false},
		{"omitted", `{"id":42,"iid":2,"project_id":1,"state":"opened"}`, false},
		{"label removed", strings.Replace(fixtureIssue, `,"ready"`, "", 1), true},
		{"unassigned", strings.Replace(fixtureIssue, `{"id":7,"username":"alex"}`, "", 1), true},
		{"reassigned", strings.Replace(fixtureIssue, `"id":7`, `"id":9`, 1), true},
		{"closed", strings.Replace(fixtureIssue, "opened", "closed", 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := responses()
			f["issues/2"] = tc.issue
			f["repository/branches/fix/2"] = "limit"
			r := f.reader(t)
			r.labels = []string{"implement", "ready"}
			pr, err := r.RecoverPullRequest(t.Context(), 2, "release", "fix/2", fixtureSHA)
			if pr != nil || errors.Is(err, platform.ErrTriggerRevoked) != tc.revoked || platform.Retryable(err) == tc.revoked {
				t.Fatal(pr, err)
			}
			if tc.name == "closed" {
				if !errors.Is(err, platform.ErrIssueClosed) || !errors.Is(err, ErrPullRequestUncertain) {
					t.Fatal(err)
				}
			} else if !errors.Is(err, platform.ErrRateLimit) {
				t.Fatal(err)
			}
		})
	}
}
