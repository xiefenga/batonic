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

	"github.com/xiefenga/batonic/internal/platform"
)

const (
	reviewBaseSHA    = "1234567890abcdef1234567890abcdef12345678"
	unresolvedThread = `{"id":"thread","isResolved":false}`
	resolvedThread   = `{"id":"resolved","isResolved":true}`
)

func reviewJSON(id, state string, second int) string {
	return fmt.Sprintf(`{"id":%q,"state":%q,"author":{"__typename":"Bot","databaseId":8},
		"submittedAt":"2026-12-27T00:00:%02dZ","commit":{"oid":"%s"}}`, id, state, second, workspaceSHA)
}

func revisionJSON(reviews, threads string) string {
	return fmt.Sprintf(`{"data":{"repository":{"databaseId":5,"nameWithOwner":"test/project",
		"issue":{"number":42,"state":"OPEN","title":"Updated title"},
		"pullRequest":{"number":7,"state":"OPEN","updatedAt":"2026-12-27T01:00:00Z",
		"mergeable":"MERGEABLE","reviewDecision":"APPROVED","mergedBy":null,
		"author":{"__typename":"Bot","databaseId":3},
		"baseRefName":"main","headRefName":"work",
		"baseRefOid":"%[1]s","baseRef":{"target":{"oid":"%[1]s"}},"baseRepository":{"databaseId":5},
		"headRefOid":"%[2]s","headRef":{"target":{"oid":"%[2]s"}},"headRepository":{"databaseId":5},
		"reviews":{"nodes":[%[3]s],"pageInfo":{"hasNextPage":false,"endCursor":"r"}},
		"comments":{"nodes":[],"pageInfo":{"hasNextPage": false}},
  "reviewThreads":{"nodes":[%[4]s],"pageInfo":{"hasNextPage":false,"endCursor":"t"}}
	}}}}`, reviewBaseSHA, workspaceSHA, reviews, threads)
}

type reviewStep struct {
	// "-" marks a completed connection omitted from later requests.
	reviewCursor, threadCursor string
	response                   string
}

func reviewSource(t *testing.T, steps ...reviewStep) *TokenSource {
	t.Helper()
	s := &TokenSource{binding: testBinding(Coder), gate: make(chan struct{}, 1), now: time.Now,
		poller: credential{token: "polling-only", expires: time.Now().Add(time.Hour)}}
	s.api = mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer polling-only" || r.Method != http.MethodPost || r.URL.Path != "/graphql" {
			t.Fatal("expected a read-only GraphQL request")
		}
		var req struct {
			Query     string
			Variables struct {
				Owner, Name, ReviewCursor, ThreadCursor string
				Issue, Number                           int64
				ReadReviews, ReadThreads                bool
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		v := req.Variables
		if req.Query != reviewQuery || v.Owner != "test" || v.Name != "project" || v.Issue != 42 || v.Number != 7 || len(steps) == 0 {
			t.Fatal("unexpected review query")
		}
		step := steps[0]
		steps = steps[1:]
		if v.ReadReviews != (step.reviewCursor != "-") || v.ReadReviews && v.ReviewCursor != step.reviewCursor ||
			v.ReadThreads != (step.threadCursor != "-") || v.ReadThreads && v.ThreadCursor != step.threadCursor {
			t.Fatalf("unexpected connection cursor or selection: %+v", v)
		}
		_, _ = fmt.Fprint(w, step.response)
	})
	t.Cleanup(func() {
		if len(steps) != 0 {
			t.Errorf("%d unconsumed GraphQL pages", len(steps))
		}
	})
	return s
}

func observe(t *testing.T, steps ...reviewStep) (Revision, error) {
	t.Helper()
	return reviewSource(t, steps...).ObservePullRequest(t.Context(), "test/project", 42, 7, 8, "main", "work")
}

func TestReviewVerdicts(t *testing.T) {
	pass := reviewJSON("approved", "APPROVED", 2)
	change := reviewJSON("changes", "CHANGES_REQUESTED", 1)
	dismissed := reviewJSON("dismissed", "DISMISSED", 3)
	for _, tc := range []struct{ name, reviews, want string }{
		{"no evidence", "", ""},
		{"comments", reviewJSON("c", "COMMENTED", 5) + "," + reviewJSON("p", "PENDING", 4), ""},
		{"change request", change, "CHANGES_REQUESTED"},
		{"out of order", pass + "," + change + "," + reviewJSON("c", "COMMENTED", 3), "APPROVED"},
		{"dismissal", change + "," + dismissed + "," + pass, "DISMISSED"},
		{"new verdict", dismissed + "," + reviewJSON("later", "APPROVED", 5), "APPROVED"},
		{"other bot", strings.Replace(pass, "databaseId\":8", "databaseId\":9", 1), ""},
		{"user", strings.Replace(pass, "Bot", "User", 1), ""},
		{"stale approval", strings.Replace(pass, workspaceSHA, reviewBaseSHA, 1), ""},
		{"stale dismissal", pass + "," + strings.Replace(dismissed, workspaceSHA, reviewBaseSHA, 1), "APPROVED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := observe(t, reviewStep{response: revisionJSON(tc.reviews, unresolvedThread+","+resolvedThread)})
			if len(got.Evidence) != 64 {
				t.Fatal("missing review digest")
			}
			want := Revision{Evidence: got.Evidence, IssueTitle: "Updated title", ReviewObserved: true, HeadSHA: workspaceSHA, BaseSHA: reviewBaseSHA, TargetSHA: reviewBaseSHA, Verdict: tc.want, IssueState: "OPEN", OpenThreads: 1}
			if err != nil || got != want {
				t.Fatalf("result %+v, error %v", got, err)
			}
		})
	}
}

func TestIndependentReviewCursors(t *testing.T) {
	first := strings.ReplaceAll(revisionJSON(reviewJSON("a", "APPROVED", 1), unresolvedThread), `"hasNextPage":false`, `"hasNextPage":true`)
	second := strings.Replace(revisionJSON(reviewJSON("b", "CHANGES_REQUESTED", 2), unresolvedThread), `"hasNextPage":false,"endCursor":"t"`, `"hasNextPage":true,"endCursor":"t2"`, 1)
	last := revisionJSON("", `{"id":"outdated","isResolved":false}`)
	got, err := observe(t, reviewStep{"", "", first}, reviewStep{"r", "t", second}, reviewStep{"-", "t2", last})
	if err != nil || got.OpenThreads != 2 || got.Verdict != "CHANGES_REQUESTED" {
		t.Fatalf("result %+v, error %v", got, err)
	}
}

func TestReviewUncertainty(t *testing.T) {
	ok := revisionJSON(reviewJSON("approved", "APPROVED", 1), "")
	for _, tc := range []struct{ name, from, to string }{
		{"fork", `"headRepository":{"databaseId":5}`, `"headRepository":{"databaseId":6}`},
		{"wrong target", `"main"`, `"release"`},
		{"wrong branch", `"work"`, `"other"`},
		{"wrong Coder", `"databaseId":3`, `"databaseId":4`},
		{"wrong pull", `"number":7`, `"number":8`},
		{"wrong issue", `"number":42`, `"number":43`},
		{"wrong repository", `"databaseId":5`, `"databaseId":7`},
		{"stale head", workspaceSHA, reviewBaseSHA},
		{"missing target", `"baseRef"`, `"missing"`},
		{"missing mergeability", "MERGEABLE", ""},
		{"unknown reviewer bot", `"databaseId":8`, `"databaseId":null`},
		{"missing review commit", `"commit"`, `"missing"`},
		{"no threads", `"reviewThreads"`, `"missing"`},
		{"no reviews", `"reviews"`, `"missing"`},
		{"GraphQL error", `"data":`, `"errors":[{"message":"private-token"}],"data":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := observe(t, reviewStep{response: strings.Replace(ok, tc.from, tc.to, 1)})
			if !errors.Is(err, ErrReviewUncertain) || got != (Revision{}) || strings.Contains(err.Error(), "private-token") {
				t.Fatalf("result %+v, error %v", got, err)
			}
		})
	}
}

func TestConflictingReviewPages(t *testing.T) {
	first := strings.Replace(revisionJSON(reviewJSON("a", "APPROVED", 1), ""), `"hasNextPage":false`, `"hasNextPage":true`, 1)
	for _, second := range []string{
		revisionJSON(reviewJSON("b", "CHANGES_REQUESTED", 1), ""),
		revisionJSON(reviewJSON("a", "DISMISSED", 2), ""),
		strings.NewReplacer("MERGEABLE", "UNKNOWN", `"databaseId":3`, `"databaseId":4`).Replace(revisionJSON("", "")),
		strings.ReplaceAll(revisionJSON("", ""), workspaceSHA, reviewBaseSHA),
		strings.ReplaceAll(revisionJSON("", ""), reviewBaseSHA, workspaceSHA),
		first,
	} {
		if got, err := observe(t, reviewStep{"", "", first}, reviewStep{"r", "-", second}); !errors.Is(err, ErrReviewUncertain) || got != (Revision{}) {
			t.Fatalf("unexpected result %+v %v", got, err)
		}
	}
}

func TestFinalPullState(t *testing.T) {
	for _, tc := range []struct{ state, issueState, actor string }{
		{"MERGED", "OPEN", "User"}, {"MERGED", "CLOSED", "Bot"}, {"CLOSED", "OPEN", ""},
	} {
		response := strings.NewReplacer(`"number":7,"state":"OPEN"`, `"number":7,"state":"`+tc.state+`"`,
			`"number":42,"state":"OPEN"`, `"number":42,"state":"`+tc.issueState+`"`,
			`"mergedBy":null`, `"mergedBy":{"__typename":"`+tc.actor+`"}`,
			`"headRef"`, `"deleted"`).Replace(revisionJSON("", ""))
		got, err := observe(t, reviewStep{response: response})
		if err != nil || got.Merged != (tc.state == "MERGED") || got.Closed != (tc.state == "CLOSED") || got.MergedByType != tc.actor || got.IssueState != tc.issueState {
			t.Fatalf("result %+v, error %v", got, err)
		}
	}
}

func TestReviewBinding(t *testing.T) {
	s := reviewSource(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.ObservePullRequest(ctx, "test/project", 42, 7, 8, "main", "work"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.ObservePullRequest(t.Context(), "test/project", 42, 7, s.binding.BotID, "main", "work"); err == nil {
		t.Fatal("accepted self-review")
	}
	s.binding.Role = Reviewer
	if _, err := s.ObservePullRequest(t.Context(), "test/project", 42, 7, 8, "main", "work"); err == nil {
		t.Fatal("accepted Reviewer binding")
	}
}

func TestObservedRepairHead(t *testing.T) {
	// The reviewer approved the previous head. The adapter must expose the
	// replacement SHA and cannot carry that approval across the repair.
	newHead := strings.Repeat("f", 40)
	body := strings.Replace(revisionJSON(reviewJSON("approved", "APPROVED", 1), ""), workspaceSHA, newHead, 2)
	got, err := observe(t, reviewStep{response: body})
	if err != nil || got.HeadSHA != newHead || got.Verdict != "" {
		t.Fatalf("result %+v, error %v", got, err)
	}
}

func TestRecordedBaseAndLiveTarget(t *testing.T) {
	tip := strings.Repeat("a", 40)
	page := strings.Replace(revisionJSON("", ""), `"baseRef":{"target":{"oid":"`+reviewBaseSHA, `"baseRef":{"target":{"oid":"`+tip, 1)
	got, err := observe(t, reviewStep{response: page})
	if err != nil || got.BaseSHA != reviewBaseSHA || got.TargetSHA != tip || got.HeadSHA != workspaceSHA {
		t.Fatal(got, err)
	}
}

func TestTargetAncestry(t *testing.T) {
	previous, tip := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		name, status, ancestor string
		valid                  bool
	}{
		{"second advance", "ahead", previous, true},
		{"diverged", "diverged", previous, false},
		{"rewind", "behind", previous, false},
		{"wrong merge base", "ahead", reviewBaseSHA, false},
		{"missing evidence", "", previous, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pollSource(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/org/repo/compare/"+previous+"..."+tip {
					t.Fatal(r.URL)
				}
				_, _ = fmt.Fprintf(w, `{"status":%q,"ahead_by":2,"behind_by":0,"base_commit":{"sha":%q},"merge_base_commit":{"sha":%q}}`, tc.status, previous, tc.ancestor)
			})
			if err := s.VerifyFetchAdvance(t.Context(), "org/repo", previous, tip); (err == nil) != tc.valid {
				t.Fatal(err)
			}
			err := s.VerifyTarget(t.Context(), "org/repo", reviewBaseSHA, previous, reviewBaseSHA, tip)
			if errors.Is(err, platform.ErrTargetChanged) != (tc.status == "behind" || tc.status == "diverged") {
				t.Fatal("incorrect drift classification", err)
			}
			if (err == nil) != tc.valid {
				t.Fatal(err)
			}
		})
	}
}

func TestClosedIssueDuringPagination(t *testing.T) {
	first := strings.ReplaceAll(revisionJSON(reviewJSON("old", "APPROVED", 1), unresolvedThread), `"hasNextPage":false`, `"hasNextPage":true`)
	closed := strings.Replace(strings.Replace(revisionJSON("", ""), "OPEN", "CLOSED", 1), "MERGEABLE", "UNKNOWN", 1)
	got, err := observe(t, reviewStep{"", "", first}, reviewStep{"r", "t", closed})
	if !errors.Is(err, ErrMergeabilityPending) || got != (Revision{IssueState: "CLOSED"}) {
		t.Fatal(got, err)
	}
}

func TestPendingMergeability(t *testing.T) {
	page := strings.Replace(revisionJSON("", ""), "MERGEABLE", "UNKNOWN", 1)
	got, err := observe(t, reviewStep{response: page})
	if !errors.Is(err, ErrMergeabilityPending) || got != (Revision{}) {
		t.Fatal(got, err)
	}
}

func TestPendingMergeabilityRestartsPagination(t *testing.T) {
	first := strings.ReplaceAll(revisionJSON(reviewJSON("comment", "COMMENTED", 1), resolvedThread), `"hasNextPage":false`, `"hasNextPage":true`)
	pending := strings.Replace(first, "MERGEABLE", "UNKNOWN", 1)
	stale := strings.ReplaceAll(revisionJSON(reviewJSON("old", "CHANGES_REQUESTED", 3), unresolvedThread), `"hasNextPage":false`, `"hasNextPage":true`)
	last := revisionJSON(reviewJSON("new", "APPROVED", 2), "")
	for _, tc := range []struct {
		name  string
		pages []reviewStep
	}{
		{"first page", []reviewStep{{"", "", pending}, {"r", "-", last}}},
		// Both cursors must restart even when the only change on the
		// second page is GitHub finishing its mergeability calculation.
		{"same revision", []reviewStep{{"", "", first}, {"r", "t", strings.Replace(last, "MERGEABLE", "UNKNOWN", 1)}}},
		{"later page", []reviewStep{{"", "", stale}, {"r", "t", pending}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := reviewSource(t, append(tc.pages, reviewStep{"", "", first}, reviewStep{"r", "t", last})...)
			read := func() (Revision, error) {
				return s.ObservePullRequest(t.Context(), "test/project", 42, 7, 8, "main", "work")
			}
			if got, err := read(); !errors.Is(err, ErrMergeabilityPending) || got != (Revision{}) {
				t.Fatalf("incomplete read: %+v %v", got, err)
			}
			if got, err := read(); err != nil || got.Verdict != "APPROVED" || got.OpenThreads != 0 {
				t.Fatalf("fresh read: %+v %v", got, err)
			}
		})
	}
}

func TestMergeabilityAndLimits(t *testing.T) {
	for _, v := range []string{"CONFLICTING", "MERGEABLE"} {
		response := strings.Replace(revisionJSON("", ""), "MERGEABLE", v, 1)
		r, err := observe(t, reviewStep{response: response})
		if err != nil || r.Conflict != (v == "CONFLICTING") {
			t.Fatal(r, err)
		}
	}
	if _, err := observe(t, reviewStep{response: `{"errors":[{"type":"RATE_LIMITED"}]}`}); !errors.Is(err, platform.ErrRateLimit) {
		t.Fatal(err)
	}
}

func TestForbiddenRateLimit(t *testing.T) {
	for _, header := range []string{"Retry-After", "X-RateLimit-Remaining", ""} {
		s := pollSource(t, func(w http.ResponseWriter, _ *http.Request) {
			if header != "" {
				w.Header().Set(header, "0")
			}
			w.WriteHeader(403)
		})
		_, err := s.RecheckIssue(t.Context(), "org/repo", 42, []string{"ready"})
		if errors.Is(err, platform.ErrRateLimit) != (header != "") || errors.Is(err, platform.ErrPermission) != (header == "") {
			t.Fatal(err)
		}
	}
}

func TestApprovalWithNullDecision(t *testing.T) {
	response := revisionJSON(reviewJSON("approved", "APPROVED", 1), `{"id":"old","isResolved":false,"isOutdated":true}`)
	response = strings.Replace(response, `"reviewDecision":"APPROVED"`, `"reviewDecision":null`, 1)
	got, err := observe(t, reviewStep{response: response})
	if err != nil || got.Verdict != "APPROVED" || got.HeadSHA != workspaceSHA || got.OpenThreads != 1 {
		t.Fatalf("result %+v, error %v", got, err)
	}
}

func TestGraphQLRateLimitReset(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	reset := now.Add(10 * time.Minute)
	s := &TokenSource{binding: testBinding(Coder), gate: make(chan struct{}, 1), now: time.Now, poller: credential{token: "polling-only", expires: now.Add(time.Hour)}}
	s.api = mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" || r.Method != http.MethodPost {
			t.Fatal("unexpected request")
		}
		w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `{"errors":[{"type":"RATE_LIMITED","message":"private"}]}`)
	})
	_, reviewErr := s.readReviewPage(t.Context(), map[string]any{})
	_, pullErr := s.pullQuery(t.Context(), listHistory, map[string]any{}, "org/repo")
	for _, err := range []error{reviewErr, pullErr} {
		if !errors.Is(err, platform.ErrRateLimit) || !platform.RetryAt(err).Equal(reset) || strings.Contains(err.Error(), "private") {
			t.Errorf("got %v, reset %v", err, platform.RetryAt(err))
		}
	}
}

func TestIndependentReviewAndMergeEvidence(t *testing.T) {
	for _, state := range []string{"CONFLICTING", "UNKNOWN"} {
		page := strings.Replace(revisionJSON(reviewJSON("request", "CHANGES_REQUESTED", 1), ""), "MERGEABLE", state, 1)
		r, err := observe(t, reviewStep{response: page})
		if state == "UNKNOWN" {
			if !errors.Is(err, ErrMergeabilityPending) || r.Verdict != "" {
				t.Fatal(r, err)
			}
			r, _ = IncompleteEvidence(err)
		} else if err != nil {
			t.Fatal(err)
		}
		if r.Verdict != "CHANGES_REQUESTED" || r.HeadSHA != workspaceSHA || r.TargetSHA != reviewBaseSHA || r.Conflict != (state == "CONFLICTING") || r.MergeUnknown != (state == "UNKNOWN") {
			t.Fatal(r)
		}
	}
}

func TestPendingMergeabilityCompletesReviewPages(t *testing.T) {
	first := strings.ReplaceAll(revisionJSON(reviewJSON("first", "APPROVED", 1), resolvedThread), `"hasNextPage":false`, `"hasNextPage":true`)
	last := revisionJSON(reviewJSON("last", "CHANGES_REQUESTED", 2), "")
	pending := func(s string) string { return strings.Replace(s, "MERGEABLE", "UNKNOWN", 1) }
	got, err := observe(t, reviewStep{"", "", pending(first)}, reviewStep{"r", "-", pending(last)})
	facts, ok := IncompleteEvidence(err)
	if !errors.Is(err, ErrMergeabilityPending) || got != (Revision{}) || !ok || !facts.MergeUnknown || !facts.ReviewObserved || facts.Verdict != "CHANGES_REQUESTED" || facts.HeadSHA != workspaceSHA {
		t.Fatal(got, err, facts)
	}
}

func TestReviewConversation(t *testing.T) {
	first := strings.Replace(revisionJSON("", ""), `"comments":{"nodes":[],"pageInfo":{"hasNextPage": false}}`, `"comments":{"nodes":[{"id":"1","body":"bot","author":{"databaseId":3}}],"pageInfo":{"hasNextPage":true,"endCursor":"c"}}`, 1)
	second := strings.Replace(revisionJSON("", ""), `"comments":{"nodes":[]`, `"comments":{"nodes":[{"id":"2","body":" host passed ","author":{"databaseId":1}}]`, 1)
	got, err := observe(t, reviewStep{"", "", first}, reviewStep{"-", "-", second})
	var want platform.ReviewInputs
	want.Add("2", "host passed")
	if err != nil || got.OwnerInputs != want || got.Verdict != "" {
		t.Fatal(got, err)
	}
}

func TestLargeReviewConversation(t *testing.T) {
	const size = 55 << 10
	var comments []string
	for i := range 20 {
		comments = append(comments, fmt.Sprintf(`{"id":"log-%d","body":"%s","author":{"databaseId":3}}`, i, strings.Repeat("x", size)))
	}
	page := strings.Replace(revisionJSON(reviewJSON("approved", "APPROVED", 1), ""), `"comments":{"nodes":[]`, `"comments":{"nodes":[`+strings.Join(comments, ",")+`]`, 1)
	if len(page) <= 1<<20 {
		t.Fatal("expected a response larger than 1 MiB")
	}
	got, err := observe(t, reviewStep{response: page})
	if err != nil || got.Verdict != "APPROVED" || got.OwnerInputs != "" {
		t.Fatal(got, err)
	}
}

func TestOtherGraphQLReadsRetainLimit(t *testing.T) {
	page := `{"body":"` + strings.Repeat("x", 1<<20) + `"}`
	api := mockAPI(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, page) })
	var headers http.Header
	var result map[string]string
	if err := api.requestWithHeaders(t.Context(), http.MethodPost, "/graphql", "", nil, &result, &headers); err == nil {
		t.Fatal("oversized unrelated GraphQL response accepted")
	}
}
