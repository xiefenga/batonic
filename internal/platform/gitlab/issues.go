package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
)

// Issue contains untrusted prompt text only when all trigger checks pass.
type Issue = platform.Issue

type issueRow struct {
	BlockedBy                 int `json:"blocking_issues_count"`
	ID, IID                   int64
	ProjectID                 int64     `json:"project_id"`
	UpdatedAt                 time.Time `json:"updated_at"`
	Title, Description, State string
	Assignees                 []account
	Labels                    []string
}

func (r *Reader) validIssue(row issueRow) bool {
	return row.ProjectID == r.binding.ProjectID && row.ID > 0 && row.IID > 0 && (row.State == "opened" || row.State == "closed")
}

func (r *Reader) issue(ctx context.Context, number int64) (issueRow, error) {
	var row issueRow
	if number <= 0 {
		return row, errors.New("expected a positive GitLab issue number")
	}
	if _, err := r.get(ctx, fmt.Sprintf("issues/%d", number), &row); err != nil {
		return issueRow{}, err
	}
	if !r.validIssue(row) || row.IID != number {
		return issueRow{}, errors.New("cannot verify GitLab issue identity or state")
	}
	return row, nil
}

// A validated issue can disprove authorization during an MR read. Omitted
// fields cannot establish revocation or replace the full trigger recheck.
func (r *Reader) revocation(row issueRow) error {
	if row.State == "closed" {
		return platform.ErrIssueClosed
	}
	if row.Assignees != nil && !r.soleOwner(row) {
		return platform.ErrTriggerRevoked
	}
	if row.Labels != nil {
		for _, label := range r.labels {
			if !slices.Contains(row.Labels, label) {
				return platform.ErrTriggerRevoked
			}
		}
	}
	return nil
}

func (r *Reader) soleOwner(row issueRow) bool {
	return len(row.Assignees) == 1 && row.Assignees[0].ID == r.binding.OwnerID && row.Assignees[0].Username == r.binding.Owner
}

// PollIssues returns a complete pass or an error, never a partial batch.
func (r *Reader) PollIssues(ctx context.Context, labels []string) ([]Issue, error) {
	rows, err := pages[issueRow](ctx, r, "issues?scope=all&state=opened&order_by=created_at&sort=asc")
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var out []Issue
	for _, row := range rows {
		if !r.validIssue(row) || seen[row.IID] {
			return nil, errors.New("ambiguous GitLab issue listing")
		}
		seen[row.IID] = true
		i, err := r.check(ctx, row, labels)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, nil
}

// RecheckIssue refreshes the issue, history and permissions before dispatch.
func (r *Reader) RecheckIssue(ctx context.Context, number int64, labels []string) (Issue, error) {
	row, err := r.issue(ctx, number)
	if err != nil {
		return Issue{}, err
	}
	return r.check(ctx, row, labels)
}

func (r *Reader) check(ctx context.Context, row issueRow, labels []string) (Issue, error) {
	out := Issue{BlockedBy: row.BlockedBy, Number: row.IID, ID: row.ID, UpdatedAt: row.UpdatedAt}
	skip := func(reason string) (Issue, error) { out.SkipReason = reason; return out, nil }
	if row.State != "opened" {
		out.Incomplete = row.State == ""
		return skip("Expected an open issue.")
	}
	// Missing fields cannot mask a removal in a present trigger array.
	if row.Assignees != nil && !r.soleOwner(row) {
		return skip("The registered owner must be the sole assignee.")
	}
	if len(labels) == 0 {
		return skip("Configure at least one trigger label.")
	}
	required := map[string]event{}
	for _, label := range labels {
		if strings.TrimSpace(label) == "" || !slices.Contains(row.Labels, label) {
			out.Incomplete = row.Labels == nil
			return skip("Missing a required trigger label.")
		}
		required[label] = event{}
	}
	if row.Assignees == nil {
		out.Incomplete = true
		return skip("Cannot verify the sole assignee.")
	}
	if row.UpdatedAt.IsZero() {
		out.Incomplete = true
		return skip("Missing issue update time.")
	}
	path := fmt.Sprintf("issues/%d/", row.IID)
	notes, err := pages[systemNote](ctx, r, path+"notes")
	if err != nil {
		return Issue{}, err
	}
	assignment, ok := assigned(notes, r.binding.Owner)
	if !ok {
		out.Incomplete = assignment.id == 0
		return skip("Cannot verify the current assignment.")
	}
	events, err := pages[labelEvent](ctx, r, path+"resource_label_events")
	if err != nil {
		return Issue{}, err
	}
	if ok, incomplete := applied(events, row.ID, required); !ok {
		out.Incomplete = incomplete
		return skip("Cannot verify trigger label history.")
	}
	actors := map[int64]bool{assignment.actor: true}
	for _, e := range required {
		actors[e.actor] = true
	}
	for id := range actors {
		var member struct {
			ID     int64
			State  string
			Access int `json:"access_level"`
		}
		if _, err := r.get(ctx, fmt.Sprintf("members/all/%d", id), &member); err != nil {
			if errors.Is(err, readStatus(http.StatusNotFound)) {
				return skip("Cannot verify trigger actor membership.")
			}
			return Issue{}, err
		}
		// Planner, Reporter, Developer, Maintainer or Owner.
		if member.ID != id || member.State != "active" || !slices.Contains([]int{15, 20, 30, 40, 50}, member.Access) {
			return skip("Cannot verify trigger actor permissions.")
		}
	}
	out.Eligible = true
	out.Title, out.Body = row.Title, row.Description
	return out, nil
}

type event struct {
	id, actor int64
	at        time.Time
	added     bool
	label     string
}

// GitLab notes and label events can arrive newest first. Check for
// timestamp ties after each caller has deduplicated its records.
func (e *event) observe(v event) bool {
	if v.id <= 0 || v.at.IsZero() || v.actor <= 0 {
		return false
	}
	if e.at.Equal(v.at) {
		return false
	}
	if e.at.Before(v.at) {
		*e = v
	}
	return true
}

type systemNote struct {
	ID      int64
	System  *bool
	Body    string
	Author  account
	Created time.Time `json:"created_at"`
}

func assigned(notes []systemNote, owner string) (event, bool) {
	var latest event
	seen := map[int64]systemNote{}
	for _, n := range notes {
		if n.ID <= 0 || n.System == nil || n.Body == "" {
			return event{}, false
		}
		// A replay can disagree on whether this was an assignment at all.
		if prev, ok := seen[n.ID]; ok {
			if *prev.System != *n.System || prev.Body != n.Body || prev.Author.ID != n.Author.ID || !prev.Created.Equal(n.Created) {
				return event{}, false
			}
			continue
		}
		seen[n.ID] = n
		if !*n.System || !strings.Contains(strings.ToLower(n.Body), "assign") {
			continue
		}
		add := n.Body == "assigned to @"+owner
		if !add && n.Body != "unassigned @"+owner && n.Body != "removed all assignees" {
			return event{}, false
		}
		if !latest.observe(event{id: n.ID, actor: n.Author.ID, at: n.Created, added: add}) {
			return event{}, false
		}
	}
	return latest, latest.added
}

type labelEvent struct {
	ID           int64
	ResourceID   int64     `json:"resource_id"`
	ResourceType string    `json:"resource_type"`
	Created      time.Time `json:"created_at"`
	Label        struct{ Name string }
	User         account
	Action       string
}

// Only a complete scan can prove removal. Earlier events must not turn
// a malformed page or conflicting replay into a permanent denial.
func applied(events []labelEvent, issueID int64, required map[string]event) (ok, incomplete bool) {
	seen := map[int64]event{}
	for _, v := range events {
		name := v.Label.Name
		if v.ResourceID != issueID || v.ResourceType != "Issue" || name == "" || (v.Action != "add" && v.Action != "remove") {
			return false, true
		}
		// A replay can change the label name, so record every event ID.
		current := event{id: v.ID, actor: v.User.ID, at: v.Created, added: v.Action == "add", label: name}
		if prev, ok := seen[v.ID]; ok {
			if prev != current {
				return false, true
			}
			continue
		}
		seen[v.ID] = current
		e, ok := required[name]
		if !e.observe(current) {
			return false, true
		}
		if ok {
			required[name] = e
		}
	}
	for _, e := range required {
		if e.id == 0 {
			incomplete = true
		} else if !e.added {
			return false, false
		}
	}
	return !incomplete, incomplete
}
