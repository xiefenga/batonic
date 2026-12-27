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

	HeadSHA            string `json:"head_sha"`
	Status, Conclusion string
	Steps              []struct{ Name, Status, Conclusion string }
}

func (s *TokenSource) failedAttempt(ctx context.Context, base string, run actionRun) (ciOutcome, error) {
	path := fmt.Sprintf("%s/actions/runs/%d/attempts/%d/jobs", base, run.ID, run.Attempt)
	jobs, err := ciPages[actionJob](ctx, s, path, "", "jobs", "")
	if err != nil {
		return ciInfrastructure, fmt.Errorf("read failed Actions attempt: %w", err)
	}
	found := false
	for _, job := range jobs {
		// The attempt-specific endpoint can omit run_attempt. If provided it must agree.
		if job.ID <= 0 || job.RunID != run.ID || job.HeadSHA != run.HeadSHA || job.Attempt != 0 && job.Attempt != run.Attempt {
			return ciInfrastructure, errors.New("stale Actions job")
		}
		if job.Status != "completed" {
			return ciPending, nil
		}
		switch job.Conclusion {
		case "success", "skipped", "neutral":
			continue
		case "failure":
			code := false
			for _, step := range job.Steps {
				if step.Conclusion == "failure" {
					if step.Status != "completed" || !codeStep(step.Name) {
						return ciInfrastructure, nil
					}
					code = true
				}
			}
			if !code {
				return ciInfrastructure, nil
			}
			found = true
		default:
			return ciInfrastructure, nil
		}
	}
	if found {
		return ciFailed, nil
	}
	return ciInfrastructure, nil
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
