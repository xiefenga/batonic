package github

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/xiefenga/batonic/internal/platform"
)

// CI summarizes evidence for one commit. The caller owns discovery delays,
// timeouts and the decision to skip an absent pipeline in automatic mode.
type CI = platform.CI

// States are ordered by precedence. Never start a repair on partial results.
type ciOutcome int

const (
	ciEmpty ciOutcome = iota
	ciPassed
	ciFailed
	ciPending
	ciInfrastructure
)

type checkRun struct {
	ciRecord
	Name, Status, Conclusion string
	HeadSHA                  string `json:"head_sha"`
	App                      struct {
		ID   int64
		Slug string
	}
	Suite struct{ ID int64 } `json:"check_suite"`
}

type commitStatus struct {
	ciRecord
	Context, State string
}

type actionRun struct {
	ciRecord
	WorkflowID                int64  `json:"workflow_id"`
	SuiteID                   int64  `json:"check_suite_id"`
	Number                    int64  `json:"run_number"`
	HeadSHA                   string `json:"head_sha"`
	Branch                    string `json:"head_branch"`
	Event, Status, Conclusion string
}

// ObserveCI concurrently reads Checks, combined commit statuses and Actions
// using read-only installation credentials. Errors always block a pass.
func (s *TokenSource) ObserveCI(ctx context.Context, repo, sha string) (CI, error) {
	result := CI{State: "infrastructure"}
	if raw, err := hex.DecodeString(sha); err != nil || len(raw) != 20 || strings.ToLower(sha) != sha {
		return result, errors.New("specify the full CI commit SHA")
	}
	result.HeadSHA = sha
	if _, err := s.DefaultBranch(ctx, repo); err != nil {
		return result, err
	}
	base := "/repos/" + repo
	commit := base + "/commits/" + sha
	var checks []checkRun
	var statuses []commitStatus
	var runs []actionRun
	scan, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	wg.Go(func() {
		var err error
		checks, err = ciPages[checkRun](scan, s, commit+"/check-runs", "filter=latest", "check_runs", "")
		if err != nil {
			cancel(fmt.Errorf("read GitHub checks: %w", err))
		}
	})
	wg.Go(func() {
		var err error
		statuses, err = ciPages[commitStatus](scan, s, commit+"/status", "", "statuses", sha)
		if err != nil {
			cancel(fmt.Errorf("read commit statuses: %w", err))
		}
	})
	wg.Go(func() {
		var err error
		runs, err = ciPages[actionRun](scan, s, base+"/actions/runs", "head_sha="+sha, "workflow_runs", "")
		if err != nil {
			cancel(fmt.Errorf("read Actions runs: %w", err))
		}
	})
	wg.Wait()
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err := context.Cause(scan); err != nil {
		return result, err
	}
	var counts progress
	outcome, err := s.ciResult(ctx, base, sha, checks, statuses, runs, &counts)
	if err != nil {
		return result, err
	}
	if len(runs) == 0 && outcome < ciPending {
		workflows, err := ciPages[struct {
			ciRecord
			State string
		}](ctx, s, base+"/actions/workflows", "", "workflows", "")
		if err != nil {
			return result, fmt.Errorf("read configured workflows: %w", err)
		}
		for _, w := range workflows {
			switch w.State {
			case "disabled_manually", "disabled_inactivity", "disabled_fork", "deleted":
				continue
			default:
				// An external status can land before an Actions run appears.
				result.State = "empty"
				if len(checks)+len(statuses) > 0 {
					result.State = "pending"
					result.HasFailure = counts.failed
				}
				return result, nil
			}
		}
		if len(checks)+len(statuses) == 0 {
			result.State = "absent"
			return result, nil
		}
	}
	if outcome == ciPending {
		result.HasFailure = counts.failed
		if !counts.incomplete {
			result.Passed, result.Total = counts.passed, counts.total
		}
	}
	if outcome == ciFailed {
		sortEvidence(checks)
		sortEvidence(statuses)
		sortEvidence(runs)
		result.Evidence = platform.EvidenceDigest(checks, statuses, runs)
	}
	result.State = [...]string{"empty", "passed", "failed", "pending", "infrastructure"}[outcome]
	return result, nil
}

// Provider pagination order is not part of a repair authorization.
func sortEvidence[T interface{ identity() ciRecord }](rows []T) {
	slices.SortFunc(rows, func(a, b T) int {
		x, y := a.identity(), b.identity()
		return cmp.Or(cmp.Compare(x.ID, y.ID), cmp.Compare(x.Attempt, y.Attempt))
	})
}

func (s *TokenSource) ciResult(ctx context.Context, base, sha string, checks []checkRun, statuses []commitStatus, runs []actionRun, counts *progress) (ciOutcome, error) {
	outcome, err := statusOutcome(statuses, counts)
	if err != nil {
		return ciInfrastructure, err
	}
	actions, suites, err := s.actionOutcomes(ctx, base, sha, runs, counts)
	if err != nil {
		return ciInfrastructure, err
	}
	checksOutcome, err := checkOutcomes(checks, sha, suites, counts)
	return max(outcome, actions, checksOutcome), err
}

func statusOutcome(statuses []commitStatus, counts *progress) (ciOutcome, error) {
	// The combined status endpoint returns the latest result per context.
	latestStatus := make(map[string]commitStatus)
	for _, st := range statuses {
		key := strings.ToLower(st.Context)
		if key == "" || st.ID <= 0 {
			return ciInfrastructure, errors.New("incomplete commit status")
		}
		if st.ID > latestStatus[key].ID {
			latestStatus[key] = st
		}
	}
	outcome := ciEmpty
	for _, st := range latestStatus {
		switch st.State {
		case "pending":
			counts.add(ciPending)
			outcome = max(outcome, ciPending)
		case "success":
			counts.add(ciPassed)
			outcome = max(outcome, ciPassed)
		case "failure":
			counts.add(ciFailed)
			outcome = max(outcome, ciFailed)
		default:
			outcome = ciInfrastructure
		}
	}
	return outcome, nil
}

func (s *TokenSource) actionOutcomes(ctx context.Context, base, sha string, runs []actionRun, counts *progress) (ciOutcome, map[int64]actionRun, error) {
	outcome := ciEmpty
	// Reruns retain the run ID and advance run_attempt. Independent triggers
	// (for example push and pull_request) can share a workflow and head.
	type workflow struct {
		id            int64
		event, branch string
	}
	latestRun := make(map[workflow]actionRun)
	suites := make(map[int64]actionRun)
	for _, run := range runs {
		if run.Event == "" || run.HeadSHA != sha || run.ID <= 0 || run.WorkflowID <= 0 || run.Attempt <= 0 || run.Number <= 0 || run.SuiteID <= 0 {
			return ciInfrastructure, nil, errors.New("incomplete or stale Actions run")
		}
		key := workflow{run.WorkflowID, run.Event, run.Branch}
		old := latestRun[key]
		if run.Number == old.Number && run.ID != old.ID {
			return ciInfrastructure, nil, errors.New("conflicting Actions run IDs")
		}
		if run.Number > old.Number || run.Number == old.Number && run.Attempt > old.Attempt {
			latestRun[key] = run
		}
		suites[run.SuiteID] = actionRun{}
	}
	for _, run := range latestRun {
		if suites[run.SuiteID].ID != 0 {
			return ciInfrastructure, nil, errors.New("ambiguous Actions check suite")
		}
		suites[run.SuiteID] = run
		state := checkOutcome(run.Status, run.Conclusion)
		if state == ciFailed {
			var err error
			state, err = s.failedAttempt(ctx, base, run)
			if err != nil {
				return ciInfrastructure, nil, err
			}
		}
		counts.add(state)
		outcome = max(outcome, state)
	}
	return outcome, suites, nil
}

func checkOutcomes(checks []checkRun, sha string, suites map[int64]actionRun, counts *progress) (ciOutcome, error) {
	outcome := ciEmpty
	// A workflow run covers the associated job checks, including superseded
	// attempts. Do not count those checks a second time as independent CI.
	type checkKey struct {
		app, suite int64
		name       string
	}
	latestCheck := make(map[checkKey]checkRun)
	for _, check := range checks {
		if check.HeadSHA != sha || check.ID <= 0 || check.Name == "" || check.App.ID <= 0 {
			return ciInfrastructure, errors.New("incomplete or stale GitHub check")
		}
		if run, ok := suites[check.Suite.ID]; ok {
			if run.Conclusion == "success" {
				// A new attempt may start while its predecessor still supplies the workflow result.
				switch checkOutcome(check.Status, check.Conclusion) {
				case ciPending:
					counts.incomplete = true
					outcome = max(outcome, ciPending)
				case ciFailed, ciInfrastructure:
					if run.Attempt == 1 {
						outcome = ciInfrastructure
					}
				}
			}
			continue
		}
		if check.App.Slug == "github-actions" {
			counts.incomplete = true
			outcome = max(outcome, ciPending)
			continue
		}
		key := checkKey{check.App.ID, check.Suite.ID, check.Name}
		if check.ID > latestCheck[key].ID {
			latestCheck[key] = check
		}
	}
	for _, check := range latestCheck {
		state := checkOutcome(check.Status, check.Conclusion)
		if state == ciFailed && !codeStep(check.Name) {
			state = ciInfrastructure
		}
		counts.add(state)
		outcome = max(outcome, state)
	}
	return outcome, nil
}

type progress struct {
	passed, total      int
	failed, incomplete bool
}

func (p *progress) add(state ciOutcome) {
	switch state {
	case ciEmpty:
		return
	case ciPassed:
		p.passed++
	case ciFailed:
		p.failed = true
	case ciInfrastructure:
		p.incomplete = true
	}
	p.total++
}

func checkOutcome(status, conclusion string) ciOutcome {
	switch status {
	case "queued", "requested", "waiting", "pending", "in_progress":
		return ciPending
	case "completed":
		switch conclusion {
		case "success":
			return ciPassed
		case "failure":
			return ciFailed
		case "skipped", "neutral":
			return ciEmpty
		}
	}
	return ciInfrastructure
}
