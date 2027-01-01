package gitlab

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/workflow"
)

func TestPipelineEvidence(t *testing.T) {
	const merge = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const stale = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const mr = "merge_requests/3/pipelines"
	const commit = "repository/commits/" + merge
	for _, tc := range []struct {
		name, status, reason, want string
		merged                     bool
	}{
		{"branch", "success", "", "passed", false},
		{"merged", "success", "", "passed", true},
		{"delayed", "", "", "empty", false},
		{"absent", "", "", "absent", false},
		{"stale branch", "success", "", "empty", false},
		{"stale merge", "success", "", "empty", true},
		{"missing parents", "success", "", "error", true},
		{"skipped", "skipped", "", "empty", true},
		{"running", "running", "", "pending", false},
		{"script", "failed", "script_failure", "failed", true},
		{"runner", "failed", "runner_system_failure", "infrastructure", false},
		{"unknown", "failed", "", "infrastructure", false},
		{"cancel", "canceled", "", "infrastructure", true},
		{"incomplete", "success", "", "error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := responses()
			f["pipelines"] = "[]"
			f[mr] = "[]"
			f[""] = `{"id":1,"builds_access_level":"enabled"}`
			if tc.name == "absent" {
				f[""] = `{"id":1,"builds_access_level":"disabled"}`
			}
			source := fixtureSHA
			if strings.HasPrefix(tc.name, "stale") {
				source = stale
			}
			sha, ref, key := source, "fix/2", "pipelines"
			if tc.merged {
				sha, ref, key = merge, "refs/merge-requests/3/merge", mr
				f[commit] = `{"id":"` + merge + `","parent_ids":["` + stale + `","` + source + `"]}`
				if tc.name == "missing parents" {
					f[commit] = "{}"
				}
			}
			if tc.status != "" {
				f[key] = `[{"id":1,"project_id":1,"ref":"refs/merge-requests/3/head","sha":"` + stale + `","status":"failed"}]`
				f[key+":2"] = `[{"id":2,"project_id":1,"ref":"` + ref + `","sha":"` + sha + `","status":"` + tc.status + `"}]`
			}
			if tc.name == "running" {
				f[mr] = f[key+":2"]
				f[mr+":2"] = strings.NewReplacer(`"id":2`, `"id":3`, "running", "success").Replace(f[mr])
			}
			if tc.name == "incomplete" {
				f[mr] = "incomplete"
			}
			if tc.status == "failed" {
				f["pipelines/2/jobs"] = `[{"id":1,"pipeline":{"id":2,"sha":"` + sha + `"},"status":"success"}]`
				f["pipelines/2/jobs:2"] = `[{"id":2,"pipeline":{"id":2,"sha":"` + sha + `"},"status":"failed","allow_failure":false,"failure_reason":"` + tc.reason + `"}]`
			}
			ci, err := f.reader(t).ObserveCI(t.Context(), revision())
			if tc.name == "script" {
				key := "pipelines/2/jobs:2"
				f[key] = strings.Replace(f[key], `"id":2`, `"id":9`, 1)
				other, e := f.reader(t).ObserveCI(t.Context(), revision())
				if e != nil || other.State != "failed" || other.Evidence == ci.Evidence {
					t.Fatal("replacement job must change evidence", other, e)
				}
			}
			if tc.name == "running" && (ci.Total != 2 || ci.Passed != 1) {
				t.Fatal(ci, err)
			}
			if tc.want == "error" {
				if err == nil || ci.State != "infrastructure" {
					t.Fatalf("%+v %v", ci, err)
				}
				return
			}
			if err != nil || ci.State != tc.want || ci.HeadSHA != fixtureSHA {
				t.Fatalf("%+v %v", ci, err)
			}
			for _, mode := range []string{"auto", "required", "disabled"} {
				e := workflow.Evaluation{Authorized: true, Head: fixtureSHA, ObservedHead: fixtureSHA, Base: "release", ObservedBase: "release", Verdict: "APPROVED", MaxRounds: 1, Mode: mode, CI: ci.State, CIHead: ci.HeadSHA}
				want := workflow.Wait
				switch {
				case mode == "disabled" || ci.State == "passed":
					want = workflow.AwaitMerge
				case ci.State == "failed":
					want = workflow.Repair
				case ci.State == "infrastructure":
					want = workflow.Block
				}
				if got := e.Decide(); got.Action != want {
					t.Fatalf("%s: %+v", mode, got)
				}
				if want == workflow.Wait {
					e.AbsenceConfirmed = true
					e.TimedOut = true
					want = workflow.Block
					if mode == "auto" && ci.State == "absent" {
						want = workflow.AwaitMerge
					}
					if got := e.Decide(); got.Action != want {
						t.Fatalf("%s timeout: %+v", mode, got)
					}
				}
			}
		})
	}
}

func TestPipelineRace(t *testing.T) {
	var listed bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/projects/1/merge_requests/3":
			_, _ = fmt.Fprint(w, fixtureMR)
		case "/api/v4/projects/1/merge_requests/3/pipelines":
			_, _ = fmt.Fprint(w, "[]")
		case "/api/v4/projects/1/pipelines":
			if q := r.URL.Query(); q.Get("sha") != fixtureSHA || q.Get("ref") != "fix/2" {
				t.Error("missing source filters")
			}
			status := "success"
			if listed {
				status = "running"
			}
			listed = true
			_, _ = fmt.Fprintf(w, `[{"id":1,"project_id":1,"ref":"fix/2","sha":"%s","status":"%s"}]`, fixtureSHA, status)
		default:
			t.Error("unexpected endpoint")
		}
	}))
	defer server.Close()
	r := responses().reader(t)
	r.binding.Host = server.URL
	r.client.Transport = server.Client().Transport
	if ci, err := r.ObserveCI(t.Context(), revision()); err == nil || ci.State != "infrastructure" {
		t.Fatalf("%+v %v", ci, err)
	}
}
