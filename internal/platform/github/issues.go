package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
)

// Issue describes a checked issue snapshot. Title and Body are untrusted
// prompt inputs and are omitted for skipped issues. SkipReason is safe to show.
type Issue = platform.Issue

type dependencySummary struct {
	BlockedBy int `json:"blocked_by"`
}

type issueSnapshot struct {
	Dependencies       dependencySummary `json:"issue_dependencies_summary"`
	ID, Number         int64
	UpdatedAt          time.Time `json:"updated_at"`
	Title, Body, State string
	Assignees          []actor
	Labels             []struct{ Name string }
	PullRequest        json.RawMessage `json:"pull_request"`
}

func (s *TokenSource) issuePath(ctx context.Context, repo string, labels []string) (string, error) {
	if len(labels) == 0 || slices.ContainsFunc(labels, func(label string) bool { return strings.TrimSpace(label) == "" }) {
		return "", errors.New("configure at least one nonempty trigger label")
	}
	if _, err := s.DefaultBranch(ctx, repo); err != nil {
		return "", err
	}
	return "/repos/" + repo + "/issues", nil
}

// PollIssues checks open issues in the bound repository. It excludes pull
// requests and returns no partial results if listing the issues fails.
func (s *TokenSource) PollIssues(ctx context.Context, repo string, labels []string) ([]Issue, error) {
	path, err := s.issuePath(ctx, repo, labels)
	if err != nil {
		return nil, err
	}
	var issues []Issue
	seen := make(map[int64]bool)
	err = issuePages(ctx, s, path, "state=open&sort=created&direction=asc", func(rows []issueSnapshot) error {
		for _, row := range rows {
			if row.PullRequest != nil {
				continue
			}
			if row.Number <= 0 || seen[row.Number] {
				return errors.New("ambiguous GitHub issue page")
			}
			seen[row.Number] = true
			i, err := s.checkIssue(ctx, repo, labels, row)
			if err != nil {
				return err
			}
			issues = append(issues, i)
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list GitHub issues: %w", err)
	}
	return issues, nil
}

// RecheckIssue refreshes the issue, timeline and permissions immediately
// before dispatch. Compare the returned snapshot with the one used to plan it.
func (s *TokenSource) RecheckIssue(ctx context.Context, repo string, number int64, labels []string) (Issue, error) {
	if number <= 0 {
		return Issue{}, errors.New("expected a positive GitHub issue number")
	}
	path, err := s.issuePath(ctx, repo, labels)
	if err != nil {
		return Issue{}, err
	}
	var row issueSnapshot
	if err := s.read(ctx, http.MethodGet, fmt.Sprintf("%s/%d", path, number), nil, &row, nil); err != nil {
		return Issue{}, fmt.Errorf("refresh GitHub issue: %w", err)
	}
	if row.Number != number {
		return Issue{}, errors.New("GitHub returned a different issue number")
	}
	result, err := s.checkIssue(ctx, repo, labels, row)
	if ctx.Err() != nil {
		return Issue{}, ctx.Err()
	}
	return result, err
}

func (s *TokenSource) checkIssue(ctx context.Context, repo string, labels []string, row issueSnapshot) (Issue, error) {
	out := Issue{BlockedBy: row.Dependencies.BlockedBy, Number: row.Number, ID: row.ID, UpdatedAt: row.UpdatedAt}
	skip := func(reason string) (Issue, error) { out.SkipReason = reason; return out, nil }
	if row.PullRequest != nil || row.State != "open" {
		out.Incomplete = row.State == "" && row.PullRequest == nil
		return skip("Not an open issue.")
	}
	if row.ID <= 0 {
		out.Incomplete = true
		return skip("Missing issue identity.")
	}
	// Missing fields cannot mask a removal in a present trigger array.
	if row.Assignees != nil && (len(row.Assignees) != 1 || row.Assignees[0].ID != s.binding.OwnerID) {
		return skip("The registered owner must be the sole assignee.")
	}
	required := make(map[string]actor, len(labels))
	for _, label := range labels {
		if !slices.ContainsFunc(row.Labels, func(l struct{ Name string }) bool { return strings.EqualFold(l.Name, label) }) {
			out.Incomplete = row.Labels == nil
			return skip("A required trigger label is missing.")
		}
		required[strings.ToLower(label)] = actor{}
	}
	if row.Assignees == nil {
		out.Incomplete = true
		return skip("Cannot verify the sole assignee.")
	}
	if row.UpdatedAt.IsZero() {
		out.Incomplete = true
		return skip("Missing issue update time.")
	}
	evidence := triggerEvidence{ownerID: s.binding.OwnerID, labels: required}
	path := fmt.Sprintf("/repos/%s/issues/%d/timeline", repo, row.Number)
	if err := issuePages(ctx, s, path, "", evidence.observe); err != nil {
		if platform.Retryable(err) || errors.Is(err, platform.ErrCredential) || errors.Is(err, platform.ErrPermission) {
			return Issue{}, err
		}
		out.Incomplete = true
		return skip("Cannot verify the complete issue timeline.")
	}
	// A confirmed removal takes precedence over missing evidence for
	// any other trigger, independent of label map iteration order.
	if evidence.assigner.ID < 0 {
		return skip("The owner assignment was removed.")
	}
	missingLabel := false
	for _, a := range required {
		if a.ID < 0 {
			return skip("A required trigger label was removed.")
		}
		missingLabel = missingLabel || a.ID == 0
	}
	if evidence.assigner.ID == 0 {
		out.Incomplete = true
		return skip("Missing current assignment evidence.")
	}
	if missingLabel {
		out.Incomplete = true
		return skip("Missing current trigger label evidence.")
	}
	checked := make(map[actor]bool)
	if ok, err := s.authorized(ctx, repo, evidence.assigner, checked); err != nil {
		return Issue{}, err
	} else if !ok {
		return skip("Cannot verify the assignment actor's write permission.")
	}
	for _, a := range required {
		if ok, err := s.authorized(ctx, repo, a, checked); err != nil {
			return Issue{}, err
		} else if !ok {
			return skip("Cannot verify a label actor's write permission.")
		}
	}
	out.Eligible = true
	out.Title, out.Body = row.Title, row.Body
	return out, nil
}

type issueEvent struct {
	ID              int64
	Event           string
	CreatedAt       time.Time `json:"created_at"`
	Actor, Assignee actor
	Label           struct{ Name string }
}

type triggerEvidence struct {
	ownerID  int64
	assigner actor
	labels   map[string]actor
	lastTime time.Time
	lastID   int64
}

func (e *triggerEvidence) observe(events []issueEvent) error {
	for _, v := range events {
		switch v.Event {
		case "assigned", "unassigned", "labeled", "unlabeled":
		case "":
			return errors.New("missing timeline event")
		default:
			continue
		}
		// Never let a stale event override newer evidence across pages.
		if v.ID <= 0 || v.CreatedAt.IsZero() || v.CreatedAt.Before(e.lastTime) || v.CreatedAt.Equal(e.lastTime) && v.ID <= e.lastID {
			return errors.New("ambiguous trigger event order")
		}
		e.lastTime, e.lastID = v.CreatedAt, v.ID
		switch v.Event {
		case "assigned", "unassigned":
			if v.Assignee.ID <= 0 {
				return errors.New("unknown assignment target")
			}
			if v.Assignee.ID == e.ownerID {
				e.assigner = actor{ID: -1} // Explicit removal, distinct from missing history.
				if v.Event == "assigned" {
					e.assigner = v.Actor
				}
			}
		case "labeled", "unlabeled":
			label := strings.ToLower(v.Label.Name)
			if label == "" {
				return errors.New("unknown label target")
			}
			if _, ok := e.labels[label]; ok {
				e.labels[label] = actor{ID: -1}
				if v.Event == "labeled" {
					e.labels[label] = v.Actor
				}
			}
		}
	}
	return nil
}

func (s *TokenSource) authorized(ctx context.Context, repo string, a actor, checked map[actor]bool) (bool, error) {
	if checked[a] {
		return true, nil
	}
	if a.ID <= 0 || !validAccount(a.Login) {
		return false, nil
	}
	var permission struct {
		Permission string
		User       actor
	}
	path := "/repos/" + repo + "/collaborators/" + url.PathEscape(a.Login) + "/permission"
	if err := s.read(ctx, http.MethodGet, path, nil, &permission, nil); err != nil {
		if errors.Is(err, platform.ErrPermission) || errors.Is(err, statusError(http.StatusNotFound)) {
			return false, nil
		}
		return false, err
	}
	if permission.User.ID != a.ID || !strings.EqualFold(permission.User.Login, a.Login) {
		return false, nil
	}
	switch permission.Permission {
	case "admin", "maintain", "write":
		checked[a] = true
		return true, nil
	default:
		return false, nil
	}
}

// BranchSHA resolves an exact branch in the registered repository.
func (s *TokenSource) BranchSHA(ctx context.Context, repo, branch string) (string, error) {
	if branch == "" || branch == "." || branch == ".." || strings.ContainsAny(branch, "*?[]\r\n") {
		return "", errors.New("specify an exact GitHub branch")
	}
	if _, err := s.DefaultBranch(ctx, repo); err != nil {
		return "", err
	}
	var result struct {
		Name   string
		Commit struct{ SHA string }
	}
	path := "/repos/" + repo + "/branches/" + url.PathEscape(branch)
	if err := s.read(ctx, http.MethodGet, path, nil, &result, nil); err != nil {
		if errors.Is(err, statusError(http.StatusNotFound)) {
			return "", platform.ErrBranchMissing
		}
		return "", fmt.Errorf("read GitHub target branch: %w", err)
	}
	valid, _ := regexp.MatchString(`^[0-9a-f]{40}$`, result.Commit.SHA)
	if result.Name != branch || !valid {
		return "", errors.New("cannot verify GitHub target branch head")
	}
	return result.Commit.SHA, nil
}
