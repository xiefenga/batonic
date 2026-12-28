package gitlab

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestApprovalResponses(t *testing.T) {
	const compact = `{"user_has_approved":true,"user_can_approve":false,"approved":false,"approved_by":[{"user":{"id":9}}]}`
	const withdrawal = `{"user_has_approved":false,"user_can_approve":true,"approved":true,"approved_by":[{"user":{"id":8}}]}`
	for _, tc := range []struct {
		name, body      string
		withdraw, valid bool
	}{
		{"compact", compact, false, true},
		{"matching author", fixtureMR, false, true},
		{"wrong withdrawal author", `{"author":{"id":8},` + withdrawal[1:], true, false},
		{"null author", `{"id":43,"author":null}`, false, false},
		{"missing author ID", `{"id":43,"author":{}}`, false, false},
		{"string author ID", `{"id":43,"author":{"id":"4"}}`, false, false},
		{"duplicate author", `{"id":43,"author":{"id":8},"author":{"id":4}}`, false, false},
		{"duplicate author ID", `{"id":43,"author":{"id":8,"id":4}}`, false, false},
		{"withdraw", withdrawal, true, true},
		{"wrong action", withdrawal, false, false},
		{"still approved", compact, true, false},
		{"wrong actor", strings.Replace(compact, "9", "8", 1), false, false},
		{"duplicate user ID", strings.Replace(compact, `"id":9`, `"id":8,"id":9`, 1), false, false},
		{"duplicate actor", strings.Replace(compact, "[", `[{"user":{"id":9}},`, 1), false, false},
		{"null list", strings.Replace(withdrawal, `[{"user":{"id":8}}]`, "null", 1), true, false},
		{"missing action", `{"approved":true,"approved_by":[{"user":{"id":9}}]}`, false, false},
		{"null flag", strings.Replace(compact, "false", "null", 1), false, false},
		{"bad ID", `{"id":44,` + compact[1:], false, false},
		{"null ID", `{"id":null,` + compact[1:], false, false},
		{"duplicate ID", `{"id":44,"id":43}`, false, false},
		{"wrong IID", `{"id":43,"iid":5}`, false, false},
		{"wrong project", `{"id":43,"project_id":2}`, false, false},
		{"wrong SHA", `{"id":43,"sha":"stale"}`, false, false},
		{"failed", `{"id":43,"error":"failed"}`, false, false},
		{"empty", `{}`, false, false},
		{"contradictory", `{"id":43,"approved_by":[]}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := ReviewSession{reader: responses().reader(t), pull: revision(), mrID: 43, reviewer: 9, round: ReviewRound{fixtureSHA, 1}}
			if s.validWrite([]byte(tc.body), !tc.withdraw) != tc.valid {
				t.Fatal("unexpected approval response decision")
			}
		})
	}
}

func TestApprovalPostconditions(t *testing.T) {
	for _, failure := range []string{"failed POST", "stale head", "changed MR", "wrong author", "missing membership", "malformed"} {
		t.Run(failure, func(t *testing.T) {
			posts := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := fixtureMR
				switch {
				case r.URL.Path == "/api/v4/user":
					body = `{"id":9,"state":"active"}`
				case strings.HasSuffix(r.URL.Path, "/approvals"):
					body = `{"approved_by":[]}`
					if posts > 0 && failure != "missing membership" {
						body = `{"approved_by":[{"user":{"id":9}}]}`
					}
				case r.Method == "POST":
					posts++
					if failure == "failed POST" {
						w.WriteHeader(http.StatusConflict)
					}
					body = `{"user_has_approved":true,"user_can_approve":false,"approved":true,"approved_by":[{"user":{"id":9}}]}`
					if failure == "wrong author" {
						body = strings.Replace(fixtureMR, `"author":{"id":4}`, `"author":{"id":8}`, 1)
					}
					if failure == "malformed" {
						body = "{"
					}
				case posts > 0 && failure == "stale head":
					body = strings.Replace(fixtureMR, fixtureSHA, strings.Repeat("f", 40), 1)
				case posts > 0 && failure == "changed MR":
					body = strings.Replace(fixtureMR, "43", "44", 1)
				}
				_, _ = fmt.Fprint(w, body)
			}))
			defer server.Close()
			r := responses().reader(t)
			r.binding.Host = server.URL
			r.client.Transport = server.Client().Transport
			b := r.binding
			b.Role, b.Bot.ID = "Reviewer", 9
			s, err := r.PrepareReviewAt(t.Context(), revision(), ReviewRound{fixtureSHA, 1}, b, "review-secret", true, 43)
			if err != nil {
				t.Fatal(err)
			}
			if s.Approve(t.Context()) == nil {
				t.Fatal("accepted uncertain write")
			}
			if s.proof != (ApprovalProof{}) {
				t.Fatal("uncertain write produced approval proof")
			}
			if s.Approve(t.Context()) == nil || posts != 1 {
				t.Fatal("accepted or repeated uncertain write")
			}
			if _, err := s.Observe(t.Context()); err == nil {
				t.Fatal("uncertain write became proof")
			}
		})
	}
}
