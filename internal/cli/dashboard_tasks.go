package cli

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
)

type phase struct {
	glyph, label, group, next string
	color                     int
}

func (d *dashboard) eligible(t store.TaskStatus) bool {
	if !d.online || d.failed || d.resuming || t.Paused || t.Cancelled || t.Status != "running" || t.EndedAt != 0 || t.RunID <= 0 || t.Activity == "" {
		return false
	}
	return t.Role == "Coder" && (t.Phase == "Coding" || t.Phase == "Repairing" || t.Phase == "Syncing") || t.Role == "Reviewer" && t.Phase == "RunningReview"
}

func (d *dashboard) prompting(t store.TaskStatus) bool {
	return d.eligible(t) && slices.Contains(d.Active, t.Activity)
}

func (d *dashboard) phase(t store.TaskStatus) phase {
	switch {
	case d.online && !d.failed && !d.resuming && t.Activity != "" && slices.Contains(d.Recovering, t.Activity):
		return phase{"◷", "Recovering", "waiting", "Checking interrupted work against platform evidence", amber}
	case t.Reason == "termination_unconfirmed":
		return blockedPhase(t.Reason, t.GitLab)
	case t.MergeState == "withdrawal unconfirmed":
		return phase{"!", "Unconfirmed", "blocked", "Automatic merge removal unconfirmed. Check the platform immediately.", amber}
	case t.MergeState == "already merged":
		return phase{"✓", "Merged", "done", "The change already merged", cyan}
	case t.Cancelled:
		return phase{"×", "Cancelled", "cancelled", "Cancelled", muted}
	case t.Paused:
		next := "Waiting for resume"
		if t.Reason != "" {
			next = statusValue(t.Reason)
		}
		return phase{"Ⅱ", "Paused", "paused", next, amber}
	case t.Phase == "Waiting":
		return phase{"◷", "Waiting", "waiting", statusValue(t.Reason), amber}
	case t.Phase == "Blocked" && t.Reason == store.StartupFetch && t.FetchDue > 0:
		return phase{"◷", "Waiting", "waiting", "Waiting for the next eligible fetch retry", amber}
	case t.Phase == "Blocked":
		return blockedPhase(t.Reason, t.GitLab)
	case t.Phase == "Done":
		return phase{"✓", "Done", "done", "Finished", muted}
	case t.MergeState == "waiting":
		return phase{"◷", "Waiting", "waiting", "Waiting for the daemon to recheck this merge request", amber}
	case t.MergeState == "pending":
		return phase{"◷", "Merging", "waiting", "Verify the original merge request before retrying", amber}
	case t.MergeState == "queued":
		return phase{"◷", "Queued", "waiting", "Waiting for native merge confirmation", cyan}
	case t.MergeState == "rejected":
		return phase{"!", "Rejected", "blocked", "Check platform rejection before confirming again", amber}
	case t.MergeState == "merged":
		return phase{"◷", "Merged", "waiting", "Waiting for task reconciliation", cyan}
	case t.Phase == "AwaitingMerge" && review(t) == "Local pass" && !t.ReviewUnknown:
		return phase{"◷", "Local pass", "waiting", "Check platform approvals and merge on the platform", amber}
	case t.Phase == "AwaitingMerge" && !t.MergeUnknown && !t.ReviewUnknown && !t.CIUnknown && t.Mergeability != "conflict" && review(t) == "Approved" && (ci(t) == "Pass" || ci(t) == "Absent") && !t.HasFailure:
		return phase{"✓", "Ready", "ready", "Ready for human merge", mint}
	case d.eligible(t) && slices.Contains(d.Verifying, t.Activity):
		return phase{"◷", "Verifying", "running", "Verifying platform evidence", cyan}
	case d.prompting(t) || d.eligible(t) && slices.Contains(d.Waiting, t.Activity):
		p := phase{"●", t.Phase, "running", "Waiting for the Coder", cyan}
		if t.Role == "Reviewer" {
			p.label, p.color, p.next = "Reviewing", lavender, "Waiting for the Reviewer verdict"
		}
		if !d.prompting(t) {
			p.glyph, p.next = "◷", "Waiting for the next "+t.Role+" turn"
			return p
		}
		if t.RetryRun {
			p.next = "Retrying " + p.label + " with " + t.Role
			p.label = "Retrying"
		}
		if !d.frozen && !d.reduced && !d.ascii {
			p.glyph = string([]rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")[(d.tick+d.offsets[t.ID])%10])
		}
		return p
	case t.Status == "running" || t.Phase == "RunningReview" || t.Phase == "Coding" || t.Phase == "Repairing" || t.Phase == "Syncing":
		return phase{"?", "Unverified", "unverified", "Recorded " + statusValue(t.Phase) + d.ui(" · liveness unknown"), muted}
	case t.Phase == "Pending":
		return phase{"◷", "Queued", "waiting", "Waiting for dispatch", amber}
	case t.Phase == "Reviewing" || t.Phase == "AwaitingMerge":
		if t.HeadSHA != "" && t.CIState == "pending" {
			return phase{"◷", "Waiting CI", "waiting", "Waiting for current-head checks", amber}
		}
		next := "Waiting for current-head review evidence"
		switch review(t) {
		case "Changes", "Local changes":
			next = "Reviewer requested changes - checking repair eligibility"
		case "Approved", "Local pass":
			next = "Checking CI and merge requirements for this head"
		}
		return phase{"◷", "Verifying", "waiting", next, amber}
	default:
		return phase{"?", "Unverified", "unverified", "Unknown recorded phase", muted}
	}
}

func blockedPhase(reason string, lab bool) phase {
	next := statusValue(reason) + " - " + nextStep(reason, false, false, lab)
	switch reason {
	case "review_submission_limit", "review_submission_uncertain", "review_missing", "review_dismissed", "review_conflict", "repair_limit", "turn_limit", "merge_conflict", "closed_unmerged", "issue_closed":
		return phase{"!", "Needs input", "input", next, amber}
	}
	return phase{"!", "Needs attention", "attention", next, rose}
}

func ci(t store.TaskStatus) string {
	if t.HeadSHA != "" && t.Reason != "head_changed" {
		switch t.CIState {
		case "passed":
			return "Pass"
		case "failed":
			return "Fail"
		case "pending":
			if t.HasFailure {
				return "Fail…"
			}
			if t.Total > 0 && t.Passed >= 0 && t.Passed < t.Total && t.Total <= 999 {
				return fmt.Sprintf("%d/%d", t.Passed, t.Total)
			}
			return "Pending"
		case "infrastructure":
			return "Error"
		case "empty":
			return "Empty"
		case "absent":
			return "Absent"
		}
	}
	return "—"
}

func review(t store.TaskStatus) string {
	// review_sha records a turn reservation, not a verdict.
	if t.HeadSHA != "" && t.Reason != "head_changed" {
		switch t.Review {
		case "local pass":
			return "Local pass"
		case "local changes":
			return "Local changes"
		case "local pending":
			return "Local pending"
		case "approved":
			return "Approved"
		case "changes requested":
			return "Changes"
		case "conflict":
			return "Conflict"
		case "dismissed", "pending":
			return "Pending"
		}
	}
	return "—"
}

func change(t store.TaskStatus) string {
	if t.PullRequest <= 0 {
		return "—"
	}
	if t.GitLab {
		return fmt.Sprintf("!%d", t.PullRequest)
	}
	return fmt.Sprintf("#%d", t.PullRequest)
}

func elapsed(start, end int64, now time.Time) string {
	if end == 0 {
		end = now.Unix()
	}
	if start <= 0 || end < start {
		return "—"
	}
	s := end - start
	clock := fmt.Sprintf("%02d:%02d", s/60%60, s%60)
	if s >= 3600 {
		return fmt.Sprintf("%02d:%s", s/3600, clock)
	}
	return clock
}

func project(host, repo string) string {
	if host == "" {
		return statusValue(repo)
	}
	return statusValue(host) + "/" + statusValue(repo)
}

func (d *dashboard) table() string {
	d.rows = d.rows[:0]
	filter := strings.ToLower(d.views[d.tab].filter)
	add := func(r dashboardRow, search string) bool {
		if filter != "" && !strings.Contains(strings.ToLower(search), filter) {
			return false
		}
		d.rows = append(d.rows, r)
		return true
	}
	switch d.tab {
	case 1:
		for _, p := range d.data.Projects {
			state := d.ui("○ disabled")
			if p.Enabled {
				state = d.ui("● enabled")
			}
			line := fmt.Sprintf("%-11s %4d  %s", state, p.ID, project(p.Host, p.Repository))
			add(dashboardRow{id: p.ID, line: line, details: "Polling preference  " + line}, line)
		}
		return fmt.Sprintf("%d projects", len(d.rows))
	case 2:
		for _, r := range d.data.Runs {
			state := statusValue(r.Status)
			now := d.at
			if state == "running" {
				state = "? Unverified"
				for _, t := range d.data.Tasks {
					if t.RunID == r.ID && t.ID == r.TaskID && r.Role == t.Role && r.EndedAt == 0 {
						p := d.phase(t)
						if p.group != "running" {
							break
						}
						state = d.ui(p.glyph + " " + p.label)
						if d.prompting(t) {
							state = d.ui("● Active")
						}
						now = d.now
						d.ticking = true
						break
					}
				}
			}
			line := fmt.Sprintf("%5d %-12s #%d %s %s/%s %s", r.ID, state, r.Issue, project(r.Host, r.Repository), statusValue(r.Role), statusValue(r.Agent), d.ui(elapsed(r.StartedAt, r.EndedAt, now)))
			add(dashboardRow{id: r.ID, line: line, details: fmt.Sprintf("Run %s\nStarted %s", line, time.Unix(r.StartedAt, 0).UTC().Format(time.RFC3339))}, line+" "+r.Status)
		}
		return fmt.Sprintf("%d runs (latest 100)", len(d.rows))
	}
	counts := map[string]int{}
	for i := range d.data.Tasks {
		t := &d.data.Tasks[i]
		if !d.all && t.Reason != "termination_unconfirmed" && (t.Cancelled || t.Phase == "Done") {
			continue
		}
		p := d.phase(*t)
		search := fmt.Sprintf("#%d %s %s %s %s %s %s %s %s %s %s", t.Issue, project(t.Host, t.Repository), t.Phase, p.label, t.Status, t.Reason, t.Agent, t.Role, change(*t), review(*t), ci(*t))
		if add(dashboardRow{id: t.ID, task: t, state: p}, search+" "+t.Title+" "+t.Review+" "+t.CIState) {
			counts[p.group]++
		}
	}
	var totals []string
	groups := []string{"input", "attention", "running", "waiting", "unverified", "paused", "ready", "done", "cancelled"}
	colors := [...]int{amber, rose, cyan, amber, muted, amber, mint, muted, muted}
	slices.SortStableFunc(d.rows, func(a, b dashboardRow) int {
		return slices.Index(groups, a.state.group) - slices.Index(groups, b.state.group)
	})
	for i, g := range groups {
		if counts[g] == 0 {
			continue
		}
		totals = append(totals, d.paint(colors[i], fmt.Sprintf("%d %s", counts[g], g)))
	}
	if len(totals) == 0 {
		return "0 tasks"
	}
	return strings.Join(totals, "  ")
}

func (d *dashboard) issueTitle(t store.TaskStatus) string {
	title := store.DisplayTitle(t.Title)
	if title == "" {
		title = project(t.Host, t.Repository)
	}
	if len(d.data.Projects) > 1 {
		return fmt.Sprintf("P%d %s", t.ProjectID, title)
	}
	return title
}

func (d *dashboard) taskClient(t store.TaskStatus) string {
	if t.RunID == 0 || t.Agent == "" {
		return d.ui("—")
	}
	switch strings.ToLower(t.Agent) {
	case "codex":
		return "Codex"
	case "claude", "claude-code":
		return "Claude Code"
	case "pi":
		return "Pi"
	default:
		return t.Agent
	}
}

func (d *dashboard) issueCell(title string, width int) string {
	part, used := fit(title, width)
	if part != title {
		mark := "…"
		if d.ascii {
			mark = "..."
		}
		mark, cells := fit(mark, width)
		part, used = fit(title, width-cells)
		part += mark
		used += cells
	}
	return part + strings.Repeat(" ", width-used)
}

func (d *dashboard) taskLine(r dashboardRow, w int, selected bool) string {
	id, title, label, client, pr, verdict, checks, age := "ID", "ISSUE", "PHASE", "CLIENT", "PR/MR", "REVIEW", "CI", "RUN TIME"
	if r.task != nil {
		t := *r.task
		id = fmt.Sprintf("#%d", t.Issue)
		title = d.issueTitle(t)
		if t.Phase == "Waiting" {
			title = d.ui(statusValue(t.Reason)+" · ") + title
		}
		client = statusValue(d.taskClient(t))

		label = d.paint(r.state.color, d.ui(r.state.glyph)+" "+r.state.label)
		pr, verdict, checks = d.ui(change(t)), d.ui(review(t)), d.ui(ci(t))
		switch checks {
		case "Pass":
			checks = d.paint(mint, checks)
		case "Fail", "Error", d.ui("Fail…"):
			checks = d.paint(rose, checks)
		default:
			if t.CIState == "pending" {
				checks = d.paint(amber, checks)
			}
		}
		switch verdict {
		case "Approved", "Local pass":
			verdict = d.paint(mint, verdict)
		case "Changes", "Local changes":
			verdict = d.paint(rose, verdict)
		}
		now := d.at
		if r.state.group == "running" {
			now = d.now
			d.ticking = true
			d.moving = d.moving || d.prompting(t) && !d.frozen && !d.reduced && !d.ascii
		}
		age = d.ui(elapsed(t.StartedAt, t.EndedAt, now))
	}
	if w < 48 {
		if r.task == nil {
			return d.ui("ID / ISSUE   PHASE · RUN TIME")
		}
		_, cells := fit(label, w)
		if w < 8+cells+1+len(age) {
			return pad(id, min(8, max(0, w-cells-1))) + label
		}
		return align(pad(id, 8)+label, age, w)
	}
	tail := pad(label, 18)
	if w >= 68 {
		tail += pad(client, 11) + "  "
	}
	if w >= 88 {
		tail += pad(pr, 9)
	}
	if w >= 106 {
		tail += pad(verdict, 11)
	}
	if w >= 88 {
		tail += pad(checks, 9)
	}
	age, _ = fit(age, 10)
	tail += align("", age, 10)
	_, size := fit(tail, 100)
	title = d.issueCell(title, w-size-10)
	if selected {
		title = d.bold(title)
	}
	return pad(id, 8) + title + "  " + tail
}

func (d *dashboard) events(t store.TaskStatus) []string {
	var rows []string
	event := func(at int64, role, action string) {
		if at > 0 {
			rows = append(rows, time.Unix(at, 0).UTC().Format("15:04:05")+d.ui("  │ ")+statusValue(role)+" "+action)
		}
	}
	for _, r := range d.data.Runs {
		if r.TaskID == t.ID && r.ID < t.RunID {
			event(r.EndedAt, r.Role, "ended")
			event(r.StartedAt, r.Role, "started")
			break
		}
	}
	slices.Reverse(rows)
	event(t.StartedAt, t.Role, "started")
	event(t.EndedAt, t.Role, "ended")
	if len(t.Events) > 0 {
		rows = nil
		for _, e := range t.Events {
			rows = append(rows, time.Unix(e.At, 0).UTC().Format("15:04:05")+d.ui("  │ ")+statusValue(e.Fact))
		}
	}
	if n := len(rows); n > 0 {
		rows[n-1] = strings.Replace(rows[n-1], d.ui("│"), d.ui("└"), 1)
		rows = rows[max(0, n-3):]
	}
	return append([]string{d.ui("RECENT EVENTS · OBSERVED UTC")}, rows...)
}

func (d *dashboard) summary(r dashboardRow, w int, stack bool) []string {
	t := *r.task
	meta := "No runs recorded"
	if t.RunID != 0 {
		sha := t.HeadSHA
		if sha == "" {
			sha = t.Revision
		}
		if sha == "" {
			sha = d.ui("—")
		}
		meta = fmt.Sprintf(d.ui("Run %d · %s / %s · %.7s"), t.RunID, statusValue(t.Role), statusValue(d.taskClient(t)), statusValue(sha))
	}
	left := []string{d.paint(muted, "SELECTED TASK"), d.bold(fmt.Sprintf("#%d %s", t.Issue, d.issueTitle(t))), d.paint(muted, meta), d.paint(r.state.color, d.ui("→ ")+r.state.next)}
	right := d.events(t)
	actions := revisionActions(t)
	if t.CIDetail != "" && len(actions) < 4 {
		actions = append(actions, d.ui(statusValue(t.CIDetail)))
	}
	if len(actions) > 0 {
		right = actions
		if len(actions) < 4 {
			right = append([]string{"REVISION FINDINGS"}, actions...)
		}
		if w < 90 {
			if len(actions) < 4 {
				left = append(left[:1], actions...)
			} else {
				left = actions
			}
			if !stack {
				return left
			}
			right = d.events(t)
		}
	}
	if w >= 90 && w < 108 {
		left[0] += d.paint(muted, d.ui(" · Review ")+d.ui(review(t)))
	}
	if w < 90 {
		left = append(left, fmt.Sprintf("PR/MR %s   Review %s   CI %s", d.ui(change(t)), d.ui(review(t)), d.ui(ci(t))))
		if stack {
			left = append(left, right...)
			for len(left) < 9 {
				left = append(left, "")
			}
		}
		return left
	}
	for i := range left {
		left[i] = pad(left[i], w*54/100) + d.paint(rule, d.ui(" │ "))
		if i < len(right) {
			left[i] += d.paint(muted, right[i])
		}
	}
	return left
}

func revisionActions(t store.TaskStatus) []string {
	if t.HeadSHA == "" || t.Reason == "head_changed" || t.Phase == "Done" {
		return nil
	}
	findings := workflow.RepairContext{Conflict: t.Mergeability == "conflict", ChangesRequested: t.Review == "changes requested" || t.Review == "local changes", Failed: t.CIState == "failed", Infrastructure: t.CIState == "infrastructure"}
	actions := findings.Actions()
	if t.HasFailure && t.CIState == "pending" {
		actions = append(actions, "CI failure pending - wait for checks")
	}
	if t.Review == "conflict" || t.Review == "dismissed" {
		actions = append(actions, "Review "+t.Review+" - verify verdict")
	}
	var unknown []string
	if t.ReviewUnknown {
		unknown = append(unknown, "review")
	}
	if t.CIUnknown {
		unknown = append(unknown, "CI")
	}
	if t.MergeUnknown {
		unknown = append(unknown, "merge")
	}
	if len(unknown) > 0 {
		actions = append(actions, "Unverified - check "+strings.Join(unknown, ", "))
	}
	return actions
}
