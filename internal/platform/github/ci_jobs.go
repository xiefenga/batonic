package github

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

type actionJob struct {
	ciRecord
	RunID int64 `json:"run_id"`

	HeadSHA                  string `json:"head_sha"`
	Name, Status, Conclusion string
	Steps                    []struct{ Name, Status, Conclusion string }
}

func (s *TokenSource) inspectAttempt(ctx context.Context, base string, run actionRun, checks []checkRun, counts *progress) (ciOutcome, error) {
	path := fmt.Sprintf("%s/actions/runs/%d/attempts/%d/jobs", base, run.ID, run.Attempt)
	jobs, err := ciPages[actionJob](ctx, s, path, "", "jobs", "")
	if err != nil {
		return ciInfrastructure, fmt.Errorf("read Actions attempt: %w", err)
	}
	for _, job := range jobs {
		// The attempt-specific endpoint can omit run_attempt. If provided it must agree.
		if job.ID <= 0 || job.RunID != run.ID || job.HeadSHA != run.HeadSHA || job.Attempt != 0 && job.Attempt != run.Attempt {
			return ciInfrastructure, errors.New("stale Actions job")
		}
	}
	if run.Attempt > 1 {
		jobs, err = s.retainFailures(ctx, base, run, checks, jobs)
		if err != nil {
			return ciInfrastructure, err
		}
	}
	state := ciEmpty
	cancelled := false
	for _, job := range jobs {
		counts.jobs[job.ID] = job
		if job.Status != "completed" {
			state = max(state, ciPending)
			continue
		}
		switch job.Conclusion {
		case "success":
			state = max(state, ciPassed)
		case "cancelled":
			cancelled = true
		case "skipped", "neutral":
			continue
		case "failure":
			code := false
			for _, step := range job.Steps {
				if step.Conclusion == "failure" {
					if step.Status != "completed" || !codeStep(step.Name) {
						state = ciInfrastructure
					}
					code = true
				}
			}
			if !code {
				state = ciInfrastructure
			}
			state = max(state, ciFailed)
		default:
			state = ciInfrastructure
		}
	}
	if run.Conclusion == "cancelled" && !cancelled || run.Conclusion == "failure" && state < ciFailed {
		return ciInfrastructure, nil
	}
	return state, nil
}

// A partial rerun omits untouched jobs from its attempt. Only inspect older
// failures still identified by the latest check for this suite and provider.
func (s *TokenSource) retainFailures(ctx context.Context, base string, run actionRun, checks []checkRun, jobs []actionJob) ([]actionJob, error) {
	current := make(map[string]bool)
	for _, job := range jobs {
		current[job.Name] = true
	}
	retained := make(map[string]int64)
	for _, check := range checks {
		if check.Suite.ID == run.SuiteID && check.Conclusion == "failure" && !current[check.Name] {
			retained[check.Name] = check.ID
		}
	}
	if len(retained) == 0 {
		return jobs, nil
	}
	path := fmt.Sprintf("%s/actions/runs/%d/jobs", base, run.ID)
	history, err := ciPages[actionJob](ctx, s, path, "filter=all", "jobs", "")
	if err != nil {
		return nil, fmt.Errorf("read Actions job history: %w", err)
	}
	latest := make(map[string]actionJob)
	for _, job := range history {
		if _, ok := retained[job.Name]; !ok {
			continue
		}
		if job.RunID != run.ID || job.HeadSHA != run.HeadSHA || job.Attempt <= 0 || job.Attempt > run.Attempt || job.ID <= 0 {
			return nil, errors.New("stale Actions job history")
		}
		prev := latest[job.Name]
		if job.Attempt > prev.Attempt || job.Attempt == prev.Attempt && job.ID > prev.ID {
			latest[job.Name] = job
		}
	}
	for name, id := range retained {
		job := latest[name]
		if job.ID == id && job.Attempt < run.Attempt && job.Status == "completed" && job.Conclusion == "failure" {
			jobs = append(jobs, job)
		}
	}
	return jobs, nil
}

// Treat unfamiliar step names conservatively. Never inspect or log raw CI
// output to infer whether a runner or a test failed.
func codeStep(name string) bool {
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return r < 'a' || r > 'z' })
	code := false
	for _, word := range words {
		switch word {
		case "setup", "install", "checkout", "cache", "upload", "download", "runner", "deploy", "post", "dependencies", "artifact", "artifacts", "network", "environment":
			return false
		case "test", "tests", "testing", "build", "compile", "lint", "vet", "pytest", "eslint", "typecheck", "unittest":
			code = true
		}
	}
	return code && !strings.HasPrefix(strings.ToLower(name), "set up ")
}
