package gitlab

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"

	"github.com/xiefenga/batonic/internal/platform"
)

// CI reports the source revision even when a merged results pipeline runs
// on a synthetic commit. The caller owns discovery delays and timeouts.
type CI = platform.CI

type pipeline struct {
	ID               int64
	Project          int64 `json:"project_id"`
	SHA, Ref, Status string
}

var errPipeline = errors.New("cannot verify GitLab pipeline evidence for this MR revision")

// ObserveCI checks both branch and MR pipelines. Only disabled project CI
// establishes absence. Skips and empty listings cannot establish success.
func (r *Reader) ObserveCI(ctx context.Context, p PullRequest) (CI, error) {
	return r.observeCI(ctx, p, false)
}

// PollCI includes findings on conflicted MRs. Admission must recheck both
// MR reads with ObserveCI before a repair can spend a round.
func (r *Reader) PollCI(ctx context.Context, p PullRequest) (CI, error) {
	return r.observeCI(ctx, p, true)
}

func (r *Reader) observeCI(ctx context.Context, p PullRequest, allowConflict bool) (CI, error) {
	blocked := CI{HeadSHA: p.HeadSHA, State: "infrastructure"}
	id, err := r.readOpen(ctx, p, allowConflict)
	if err != nil {
		return blocked, err
	}
	list, err := r.pipelines(ctx, p)
	if err != nil {
		return blocked, err
	}
	failures := map[int64][]int64{}
	states := map[string]bool{}
	var passed, total int
	for _, v := range list {
		state, err := r.pipelineState(ctx, v, failures)
		if err != nil {
			return blocked, err
		}
		states[state] = true
		if state != "empty" {
			total++
		}
		if state == "passed" {
			passed++
		}
	}
	state := "empty"
	switch {
	case states["infrastructure"]:
		state = "infrastructure"
	case states["pending"]:
		state = "pending"
	case states["failed"]:
		state = "failed"
	case states["passed"]:
		state = "passed"
	case len(list) == 0:
		var project struct {
			ID     int64
			Builds string `json:"builds_access_level"`
		}
		endpoint := fmt.Sprintf("%s/api/v4/projects/%d", r.binding.Host, r.binding.ProjectID)
		if _, err := r.request(ctx, "GET", endpoint, r.token, &project); err != nil {
			return blocked, err
		}
		if project.ID != r.binding.ProjectID || project.Builds == "" {
			return blocked, errPipeline
		}
		if project.Builds == "disabled" {
			state = "absent"
		}
	}
	again, err := r.pipelines(ctx, p)
	if err != nil {
		return blocked, err
	}
	if !maps.Equal(list, again) {
		return blocked, errPipeline
	}
	if current, err := r.readOpen(ctx, p, allowConflict); err != nil || current != id {
		return blocked, ErrPullRequestUncertain
	}
	result := CI{HeadSHA: p.HeadSHA, State: state}
	if state == "failed" {
		result.Evidence = platform.EvidenceDigest(list, failures)
	}
	if state == "pending" {
		result.Passed, result.Total, result.HasFailure = passed, total, states["failed"]
	}
	return result, nil
}

func (r *Reader) pipelines(ctx context.Context, p PullRequest) (map[int64]pipeline, error) {
	branch, err := pages[pipeline](ctx, r, "pipelines?sha="+p.HeadSHA+"&ref="+url.QueryEscape(p.Branch))
	if err != nil {
		return nil, err
	}
	mr, err := pages[pipeline](ctx, r, fmt.Sprintf("merge_requests/%d/pipelines", p.Number))
	if err != nil {
		return nil, err
	}
	result := map[int64]pipeline{}
	prefix := fmt.Sprintf("refs/merge-requests/%d/", p.Number)
	for _, v := range append(branch, mr...) {
		if v.ID <= 0 || v.Project != r.binding.ProjectID || !validRevision(p.Target, p.Branch, v.SHA) {
			return nil, errPipeline
		}
		switch v.Ref {
		case p.Branch, prefix + "head":
			if v.SHA != p.HeadSHA {
				continue
			}
		case prefix + "merge":
			// GitLab merges the source into the target. Only the second
			// parent establishes the source, even if the target matches.
			var commit struct {
				ID      string
				Parents []string `json:"parent_ids"`
			}
			if _, err := r.get(ctx, "repository/commits/"+v.SHA, &commit); err != nil {
				return nil, err
			}
			if commit.ID != v.SHA || len(commit.Parents) != 2 || !validRevision(p.Target, p.Branch, commit.Parents[0]) || !validRevision(p.Target, p.Branch, commit.Parents[1]) {
				return nil, errPipeline
			}
			if commit.Parents[1] != p.HeadSHA {
				continue
			}
		default:
			return nil, errPipeline
		}
		if prior, ok := result[v.ID]; ok && prior != v {
			return nil, errPipeline
		}
		result[v.ID] = v
	}
	return result, nil
}

func (r *Reader) pipelineState(ctx context.Context, v pipeline, failures map[int64][]int64) (string, error) {
	switch v.Status {
	case "success":
		return "passed", nil
	case "skipped":
		return "empty", nil
	case "created", "waiting_for_resource", "preparing", "pending", "running", "scheduled", "manual":
		return "pending", nil
	case "canceled":
		return "infrastructure", nil
	case "failed":
	default:
		return "", errPipeline
	}
	jobs, err := pages[struct {
		ID       int64
		Status   string
		Reason   string `json:"failure_reason"`
		Allowed  *bool  `json:"allow_failure"`
		Pipeline struct {
			ID  int64
			SHA string
		}
	}](ctx, r, fmt.Sprintf("pipelines/%d/jobs", v.ID))
	if err != nil {
		return "", err
	}
	failed := false
	for _, job := range jobs {
		if job.ID <= 0 || job.Pipeline.ID != v.ID || job.Pipeline.SHA != v.SHA || job.Status == "" {
			return "", errPipeline
		}
		if job.Status != "failed" {
			continue
		}
		if job.Allowed == nil {
			return "", errPipeline
		}
		if *job.Allowed {
			continue
		}
		if job.Reason != "script_failure" {
			return "infrastructure", nil
		}
		failures[v.ID] = append(failures[v.ID], job.ID)
		failed = true
	}
	if !failed {
		return "infrastructure", nil
	}
	slices.Sort(failures[v.ID])
	return "failed", nil
}
