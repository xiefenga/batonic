package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	ciSHA         = "0123456789abcdef0123456789abcdef01234567"
	checkPath     = "/repos/org/repo/commits/" + ciSHA + "/check-runs"
	statusPath    = "/repos/org/repo/commits/" + ciSHA + "/status"
	runsPath      = "/repos/org/repo/actions/runs"
	jobsPath      = runsPath + "/8/attempts/2/jobs"
	workflowsPath = "/repos/org/repo/actions/workflows"
	ciRun         = `{"id":8,"workflow_id":12,"head_sha":"` + ciSHA + `","event":"pull_request","check_suite_id":9,"run_number":4,"run_attempt":2,"status":"completed","conclusion":"success"}`
	ciCheck       = `{"id":17,"name":"unit tests","app":{"id":7},"head_sha":"` + ciSHA + `","status":"completed","conclusion":"success"}`
	ciStatus      = `{"id":11,"context":"tests","state":"success"}`
	ciJob         = `{"id":44,"run_id":8,"run_attempt":2,"head_sha":"` + ciSHA + `","status":"completed","conclusion":"failure","steps":[{"name":"Run go test ./...","status":"completed","conclusion":"failure"}]}`
)

func ciList(field string, rows ...string) string {
	return fmt.Sprintf(`{"total_count":%d,"%s":[%s],"sha":"%s"}`, len(rows), field, strings.Join(rows, ","), ciSHA)
}

func ciHandler(t *testing.T, results map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "1" || r.URL.Query().Get("per_page") != "100" {
			t.Error("missing initial page parameters")
		}
		if r.URL.Path == runsPath && r.URL.Query().Get("head_sha") != ciSHA {
			t.Error("missing requested Actions head")
		}
		if r.URL.Path == checkPath && r.URL.Query().Get("filter") != "latest" {
			t.Error("missing latest filter")
		}
		if body, ok := results[r.URL.Path]; ok {
			if body == "denied" {
				http.Error(w, "private-token", http.StatusForbidden)
				return
			}
			_, _ = fmt.Fprint(w, body)
			return
		}
		switch r.URL.Path {
		case checkPath:
			_, _ = fmt.Fprint(w, ciList("check_runs"))
		case statusPath:
			_, _ = fmt.Fprint(w, ciList("statuses"))
		case runsPath:
			_, _ = fmt.Fprint(w, ciList("workflow_runs"))
		case workflowsPath:
			_, _ = fmt.Fprint(w, ciList("workflows"))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}
}

func TestConcurrentCISurfaces(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ready := make(chan struct{})
	var count atomic.Int32
	serve := ciHandler(t, map[string]string{checkPath: ciList("check_runs", ciCheck), statusPath: ciList("statuses", ciStatus), runsPath: ciList("workflow_runs", ciRun)})
	s := pollSource(t, func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) == 3 {
			close(ready)
		}
		select {
		case <-ready:
			serve(w, r)
		case <-ctx.Done():
			t.Error("initial requests did not overlap")
		}
	})
	result, err := s.ObserveCI(ctx, "org/repo", ciSHA)
	if err != nil || result.State != "passed" || result.HeadSHA != ciSHA || count.Load() != 3 {
		t.Fatalf("result %+v, error %v", result, err)
	}
}

func TestCIOutcomes(t *testing.T) {
	failed := strings.Replace(ciRun, "success", "failure", 1)
	old := strings.Replace(failed, `"run_attempt":2`, `"run_attempt":1`, 1)
	queued := strings.ReplaceAll(strings.Replace(ciRun, "completed", "queued", 1), `"success"`, "null")
	oldCheck := strings.Replace(strings.Replace(ciCheck, "success", "failure", 1), `"id":17`, `"id":16`, 1)
	matched := strings.Replace(oldCheck, `"id":16`, `"id":16,"check_suite":{"id":9}`, 1)
	configured := ciList("workflows", `{"id":5,"state":"active"}`)
	for _, tc := range []struct {
		name, want string
		results    map[string]string
	}{
		{"none", "absent", nil},
		{"configured", "empty", map[string]string{workflowsPath: configured}},
		{"disabled", "absent", map[string]string{workflowsPath: ciList("workflows", `{"id":5,"state":"disabled_manually"}`)}},
		{"external before Actions", "pending", map[string]string{statusPath: ciList("statuses", ciStatus), workflowsPath: configured}},
		{"check before run", "pending", map[string]string{checkPath: ciList("check_runs", strings.Replace(ciCheck, `"id":7`, `"id":7,"slug":"github-actions"`, 1))}},
		{"pending", "pending", map[string]string{runsPath: ciList("workflow_runs", queued)}},
		{"skipped only", "empty", map[string]string{runsPath: ciList("workflow_runs", strings.Replace(ciRun, "success", "skipped", 1))}},
		{"new attempt wins", "passed", map[string]string{runsPath: ciList("workflow_runs", ciRun, old), checkPath: ciList("check_runs", matched)}},
		{"mixed progress", "pending", map[string]string{
			runsPath:   ciList("workflow_runs", queued, old),
			statusPath: ciList("statuses", ciStatus, strings.NewReplacer("tests", "TESTS", "success", "failure", `"id":11`, `"id":10`).Replace(ciStatus)),
			checkPath:  ciList("check_runs", matched, strings.NewReplacer("success", "skipped", `"id":17`, `"id":42`).Replace(ciCheck)),
		}},
		{"independent triggers", "pending", map[string]string{runsPath: ciList("workflow_runs", ciRun, strings.NewReplacer(`"id":8`, `"id":7`, "pull_request", "push", `"check_suite_id":9`, `"check_suite_id":6`).Replace(queued))}},
		{"code failure", "failed", map[string]string{runsPath: ciList("workflow_runs", failed), jobsPath: ciList("jobs", ciJob), checkPath: ciList("check_runs", matched)}},
		{"setup failure", "infrastructure", map[string]string{runsPath: ciList("workflow_runs", failed), jobsPath: ciList("jobs", strings.Replace(ciJob, "Run go test ./...", "Set up test environment", 1))}},
		{"unknown step", "infrastructure", map[string]string{runsPath: ciList("workflow_runs", failed), jobsPath: ciList("jobs", strings.Replace(ciJob, "Run go test ./...", "Run script", 1))}},
		{"no failing jobs", "infrastructure", map[string]string{runsPath: ciList("workflow_runs", failed), jobsPath: ciList("jobs")}},
		{"cancelled", "infrastructure", map[string]string{runsPath: ciList("workflow_runs", strings.Replace(ciRun, "success", "cancelled", 1))}},
		{"status failure", "failed", map[string]string{statusPath: ciList("statuses", strings.Replace(ciStatus, "success", "failure", 1))}},
		{"status error", "infrastructure", map[string]string{statusPath: ciList("statuses", strings.Replace(ciStatus, "success", "error", 1))}},
		{"test check", "failed", map[string]string{checkPath: ciList("check_runs", oldCheck)}},
		{"latest check", "passed", map[string]string{checkPath: ciList("check_runs", ciCheck, oldCheck)}},
		{"wait even after failure", "pending", map[string]string{runsPath: ciList("workflow_runs", queued), checkPath: ciList("check_runs", oldCheck)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pollSource(t, ciHandler(t, tc.results))
			v, err := s.ObserveCI(t.Context(), "org/repo", ciSHA)
			switch tc.name {
			case "wait even after failure":
				if !v.HasFailure || v.Total != 2 {
					t.Fatal(v)
				}
			case "independent triggers", "mixed progress":
				if v.Total != 2 || v.Passed != 1 || v.HasFailure {
					t.Fatal(v)
				}
			case "check before run", "external before Actions":
				if v.Total != 0 {
					t.Fatal(v)
				}
			}
			if err != nil || v.State != tc.want || v.HeadSHA != ciSHA {
				t.Fatalf("got %+v %v, want %s", v, err, tc.want)
			}
		})
	}
}

func TestCIInconclusive(t *testing.T) {
	for name, result := range map[string]map[string]string{
		"stale status":          {statusPath: strings.Replace(ciList("statuses", ciStatus), ciSHA, "stale", 1)},
		"stale check":           {checkPath: ciList("check_runs", strings.Replace(ciCheck, ciSHA, "stale", 1))},
		"stale run":             {runsPath: ciList("workflow_runs", strings.Replace(ciRun, ciSHA, "stale", 1))},
		"stale job":             {runsPath: ciList("workflow_runs", strings.Replace(ciRun, "success", "failure", 1)), jobsPath: ciList("jobs", strings.Replace(ciJob, `"run_attempt":2`, `"run_attempt":1`, 1))},
		"workflows unavailable": {workflowsPath: "denied"},
		"checks unavailable":    {checkPath: "denied"},
		"truncated page":        {checkPath: `{"check_runs":[],"total_count":12}`},
		"missing count":         {runsPath: `{"workflow_runs":[]}`},
		"duplicate records":     {checkPath: ciList("check_runs", ciCheck, ciCheck)},
	} {
		t.Run(name, func(t *testing.T) {
			s := pollSource(t, ciHandler(t, result))
			v, err := s.ObserveCI(t.Context(), "org/repo", ciSHA)
			if err == nil || strings.Contains(err.Error(), "private-token") || v.State != "infrastructure" {
				t.Fatalf("got %+v %v", v, err)
			}
		})
	}
	s := pollSource(t, ciHandler(t, nil))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.ObserveCI(ctx, "org/repo", ciSHA); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled operation was not stopped")
	}
}

func TestCIPagination(t *testing.T) {
	for _, tc := range []struct {
		name, link string
		count      int
		want       string
	}{
		{"latest page", "https://api.github.com" + statusPath + "?page=2", 2, "passed"},
		{"cross host", "https://other.test" + statusPath + "?page=2", 2, "infrastructure"},
		{"changed total", "https://api.github.com" + statusPath + "?page=2", 3, "infrastructure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serve := ciHandler(t, nil)
			s := pollSource(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != statusPath {
					serve(w, r)
					return
				}
				body := ciStatus
				count := tc.count
				if r.URL.Query().Get("page") == "1" {
					body = strings.NewReplacer("success", "failure", `"id":11`, `"id":10`).Replace(body)
					w.Header().Set("Link", `<`+tc.link+`>; rel="next"`)
					count = 2
				}
				_, _ = fmt.Fprintf(w, `{"total_count":%d,"sha":%q,"statuses":[%s]}`, count, ciSHA, body)
			})
			v, err := s.ObserveCI(t.Context(), "org/repo", ciSHA)
			if v.State != tc.want || (err == nil) != (tc.want == "passed") {
				t.Fatalf("got %+v %v", v, err)
			}
		})
	}
}
