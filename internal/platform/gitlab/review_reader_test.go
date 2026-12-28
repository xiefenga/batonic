package gitlab

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func revision() PullRequest {
	return PullRequest{Number: 3, Branch: "fix/2", Target: "release", HeadSHA: fixtureSHA}
}

func TestReviewSession(t *testing.T) {
	for _, tc := range []struct {
		name, want             string
		prepareErr, observeErr bool
	}{
		{"retained", "APPROVED", false, false},
		{"reviewers missing", "APPROVED", false, false},
		{"missing reviewer continuation", "", false, true},
		{"still present", "", true, false},
		{"missing approvals", "", true, false},
		{"wrong user", "", true, false},
		{"changed head", "", false, true},
		{"racing approval", "", false, true},
		{"unsupported", "", false, false},
		{"unavailable", "", false, true},
		{"unproven", "CONFLICT", false, false},
		{"finding", "CHANGES_REQUESTED", false, false},
		{"request", "CHANGES_REQUESTED", false, false},
		{"conflict", "CONFLICT", false, false},
		{"suggestion", "", false, false},
		{"mixed", "CONFLICT", false, false},
		{"bold blocking", "CONFLICT", false, false},
		{"indented example", "", false, false},
		{"ambiguous", "", false, true},
		{"question", "", false, false},
		{"optional", "", false, false},
		{"comment", "", false, false},
		{"missing body", "", false, true},
		{"stale", "", false, false},
		{"unknown position", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			approve := tc.name == "reviewers missing" || tc.name == "missing reviewer continuation" || tc.name == "retained" || tc.name == "conflict" || tc.name == "mixed" || tc.name == "bold blocking"
			approved := approve || tc.name == "still present"
			withdrawn, verified, observing := false, false, false
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := strings.TrimPrefix(r.URL.Path, "/api/v4/projects/1/merge_requests/3")
				token := "test-secret"
				if path == "/api/v4/user" || r.Method == "POST" {
					token = "review-secret"
				}
				if r.Header.Get("PRIVATE-TOKEN") != token {
					t.Error("wrong role")
				}
				second := r.URL.Query().Get("page") == "2"
				send := func(body string) { _, _ = fmt.Fprint(w, body) }
				switch path {
				case "/api/v4/user":
					if tc.name == "wrong user" {
						send(`{"id":4,"state":"active"}`)
						return
					}
					send(`{"id":9,"state":"active"}`)
				case "":
					if observing && tc.name == "changed head" {
						send(strings.ReplaceAll(fixtureMR, fixtureSHA, strings.Repeat("f", 40)))
						return
					}
					send(fixtureMR)
				case "/approvals":
					if tc.name == "missing approvals" {
						send(`{"approved":true}`)
						return
					}
					if !second {
						w.Header().Set("X-Next-Page", "2")
						send(`{"approved":true,"approved_by":[{"user":{"id":8}}]}`)
						return
					}
					if approved || tc.name == "unproven" && verified {
						send(`{"approved_by":[{"user":{"id":9}}]}`)
						return
					}
					verified = true
					send(`{"approved_by":[]}`)
				case "/unapprove":
					if r.Method != "POST" || !approved || withdrawn {
						t.Error("unexpected withdrawal")
					}
					withdrawn = true
					approved = tc.name == "still present"
					w.WriteHeader(http.StatusCreated)
					send(`{"id":43}`)
				case "/approve":
					if r.Method != "POST" || !verified || !withdrawn || approved || r.URL.Query().Get("sha") != fixtureSHA {
						t.Error("unsafe approval")
					}
					approved = true
					w.WriteHeader(http.StatusCreated)
					send(`{"id":43}`)
				case "/discussions":
					observing = true
					if tc.name == "racing approval" {
						approved = true
					}
					if !second {
						w.Header().Set("X-Next-Page", "2")
						send(`[{"id":"a","notes":[{"resolvable":false}]}]`)
						return
					}
					head := fixtureSHA
					body := "Required fix: prevent data loss."
					extra := ""
					const patch = "```suggestion\nsave()\n```"
					switch tc.name {
					case "stale":
						head = strings.Repeat("a", 40)
					case "unknown position":
						head = ""
					case "bold blocking":
						body = "**Blocking:** prevent data loss"
					case "indented example":
						body = "Example:\n\n    Blocking: sample"
					case "question":
						body = "Does this handle empty input?"
					case "optional":
						body = "Optional: simplify the loop."
					case "comment":
						body = "This is easier to read."
					case "missing body":
						body = ""
					case "suggestion", "mixed", "ambiguous":
						switch tc.name {
						case "suggestion":
							body = patch
						case "mixed":
							body += "\n" + patch
						case "ambiguous":
							body = patch + "\nThis could lose data."
						}
						extra = `,"suggestions":[{"id":1}]`
					case "finding":
					default:
						send("[]")
						return
					}
					send(`[{"id":"b","notes":[{"id":2,"author":{"id":9},"system":false,"resolvable":true,"resolved":false,"position":{"head_sha":"` + head + `"}` + `,"body":` + strconv.Quote(body) + extra + `}]}]`)
				case "/reviewers":
					if tc.name == "reviewers missing" || tc.name == "missing reviewer continuation" && second {
						http.Error(w, "review-secret", http.StatusNotFound)
						return
					}
					if tc.name == "missing reviewer continuation" {
						w.Header().Set("X-Next-Page", "2")
						send(`[{"user":{"id":9},"state":"requested_changes"}]`)
						return
					}
					if tc.name == "unsupported" {
						t.Error("unsupported read")
					}
					if tc.name == "unavailable" {
						http.Error(w, "review-secret", http.StatusForbidden)
						return
					}
					if !second {
						w.Header().Set("X-Next-Page", "2")
						send(`[{"user":{"id":8},"state":"requested_changes"}]`)
						return
					}
					if tc.name == "request" || tc.name == "conflict" {
						send(`[{"user":{"id":9},"state":"requested_changes"}]`)
						return
					}
					send("[]")
				default:
					t.Errorf("unexpected path %s", path)
				}
			}))
			defer server.Close()
			r := responses().reader(t)
			r.binding.Host = server.URL
			r.client.Transport = server.Client().Transport
			b := r.binding
			b.Role = "Reviewer"
			b.Bot.ID = 9
			round := ReviewRound{fixtureSHA, 2}
			s, err := r.PrepareReview(t.Context(), revision(), round, b, "review-secret", tc.name != "unsupported")
			if (err != nil) != tc.prepareErr {
				t.Fatalf("prepare: %v", err)
			}
			if err != nil {
				return
			}
			if approve {
				if err := s.Approve(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			e, err := s.Observe(t.Context())
			if (err != nil) != tc.observeErr || err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatalf("observe: %v", err)
			}
			if got := e.Verdict(round, 9); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBlockingFinding(t *testing.T) {
	const patch = "```suggestion:-1+0\nBlocking: replacement text\n```"
	for _, tc := range []struct {
		body            string
		want, ambiguous bool
	}{
		{patch, false, false},
		{"**Required fix**: save changes", true, false},
		{"- __Blocking:__ save changes", true, false},
		{"*Blocking:* save changes", true, false},
		{"**Blocking:**", false, true},
		{"**Blocking: incomplete emphasis", false, true},
		{"\tBlocking: sample", false, false},
		{"~~~go\nBlocking: sample\n~~~", false, false},
		{"````\n```\nBlocking: sample\n````", false, false},
		{patch + "\nBlocking: guard the write.", true, false},
		{"Optional: rename this.\n" + patch, false, false},
		{"Blocking: fix this.\nOptional: rename.", false, true},
		{"```suggestion\nmissing fence", false, true},
		{"```text\nRequired fix: example only\n```", false, false},
	} {
		got, err := blockingFinding(tc.body, false)
		if got != tc.want || (err != nil) != tc.ambiguous {
			t.Errorf("%q: got %v, %v", tc.body, got, err)
		}
	}
}
