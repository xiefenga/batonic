package daemon

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/xiefenga/batonic/internal/store"
)

type mergeTarget struct {
	host       string
	repository int64
	branch     string
}

// tryMergeTarget reserves a local dispatch pass, including its initial fresh
// read. Overlapping polls must discard their snapshots. The durable intent
// still needs reconciliation on every pass, even after this reservation ends.
func (s *scheduler) tryMergeTarget(p project, branch string) (func(), bool) {
	if p.Host == "" || p.RepositoryID <= 0 || branch == "" {
		return nil, false
	}
	key := mergeTarget{strings.ToLower(p.Host), p.RepositoryID, branch}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mergeTargets[key] {
		return nil, false
	}
	if s.mergeTargets == nil {
		s.mergeTargets = make(map[mergeTarget]bool)
	}
	s.mergeTargets[key] = true
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.mergeTargets, key)
	}, true
}

// localMergeOrder orders a single target's pending intents for dependency
// and readiness checks. Reject inconsistent snapshots instead of choosing
// between versions of the same task or multiple claims on the same change.
func localMergeOrder(p project, branch string, tasks []store.Task) ([]store.Task, error) {
	issues := make(map[int64]bool)
	changes := make(map[int64]bool)
	var ordered []store.Task
	for _, task := range tasks {
		if task.ProjectID != p.ID || task.Target != branch || task.Issue <= 0 || task.PullRequest <= 0 ||
			issues[task.Issue] || changes[task.PullRequest] {
			return nil, store.ErrStale
		}
		issues[task.Issue], changes[task.PullRequest] = true, true
		if !task.Paused && !task.Cancelled && !task.Revoked {
			ordered = append(ordered, task)
		}
	}
	slices.SortFunc(ordered, func(a, b store.Task) int { return cmp.Compare(a.Issue, b.Issue) })
	return ordered, nil
}

// nextLocalMerge selects one request for further readiness checks. A lower
// issue number cannot hold up its own prerequisite. Re-read native links
// on each pass, including after a merge outside this daemon.
func (d dispatcher) nextLocalMerge(ctx context.Context, branch string, tasks []store.Task) (*store.Task, error) {
	ordered, err := localMergeOrder(d.p, branch, tasks)
	if err != nil {
		return nil, err
	}
	for _, task := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		issue, err := d.source.RecheckIssue(ctx, d.p.Repository, task.Issue, d.labels())
		if err != nil {
			return nil, err
		}
		if !issue.Eligible || issue.Number != task.Issue {
			continue
		}
		wait, err := d.dependencyWait(ctx, issue, branch)
		if err != nil {
			return nil, err
		}
		if wait == "" {
			return &task, nil
		}
	}
	return nil, nil
}
