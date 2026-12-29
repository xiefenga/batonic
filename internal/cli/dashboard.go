package cli

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/xiefenga/batonic/internal/store"
)

type update struct {
	data           store.Dashboard
	online, failed bool
	enabled        int
	at             time.Time
}

type cursor struct {
	id         int64
	index, top int
	filter     string
}

type dashboard struct {
	update
	issue                              int64
	all, frozen, detail, help, editing bool
	tab, offset                        int
	views                              [3]cursor
	rows                               []dashboardRow
}

type dashboardRow struct {
	id            int64
	line, details string
}

func (d *dashboard) apply(u update) {
	if d.frozen {
		return
	}
	if u.failed {
		u.data = d.data
		u.at = d.at
	}
	d.update = u
}

func (d *dashboard) key(k rune) bool {
	v := &d.views[d.tab]
	if k == 3 {
		return true
	}
	if d.editing {
		switch k {
		case 27:
			v.filter = ""
			d.editing = false
		case '\r', '\n':
			d.editing = false
		case 8, 127:
			_, n := utf8.DecodeLastRuneInString(v.filter)
			v.filter = v.filter[:len(v.filter)-n]
		default:
			if unicode.IsPrint(k) && len(v.filter) < 128 {
				v.filter += string(k)
			}
		}
		return false
	}
	switch k {
	case 'q':
		return true
	case '?':
		d.help = !d.help
		d.offset = 0
	case 27:
		switch {
		case d.help:
			d.help = false
		case d.detail:
			d.detail = false
		default:
			v.filter = ""
		}
		d.offset = 0
	case '1', '2', '3':
		d.tab = int(k - '1')
		d.help = false
		d.detail = false
		d.offset = 0
	case '/':
		d.help = false
		d.detail = false
		d.editing = true
		v.filter = ""
	case 'a':
		d.all = !d.all
	case ' ':
		d.frozen = !d.frozen
	case '\r', '\n':
		if len(d.rows) > 0 && !d.help {
			d.detail = true
			d.offset = 0
		}
	case up, down, 'j', 'k':
		delta := 1
		if k == up || k == 'k' {
			delta = -1
		}
		if d.detail || d.help {
			d.offset = max(0, d.offset+delta)
		} else if len(d.rows) > 0 {
			v.index = max(0, min(len(d.rows)-1, v.index+delta))
			v.id = d.rows[v.index].id
		}
	}
	return false
}

func elapsed(start, end int64, now time.Time) string {
	if end == 0 {
		end = now.Unix()
	}
	if start <= 0 || end < start {
		return "-"
	}
	return (time.Duration(end-start) * time.Second).String()
}

func (d *dashboard) table(width int) (string, string) {
	d.rows = d.rows[:0]
	v := &d.views[d.tab]
	filter := strings.ToLower(v.filter)
	add := func(id int64, line, details, search string) bool {
		if filter != "" && !strings.Contains(strings.ToLower(line+" "+search), filter) {
			return false
		}
		d.rows = append(d.rows, dashboardRow{id, line, details})
		return true
	}
	switch d.tab {
	case 1:
		for _, p := range d.data.Projects {
			state := "disabled"
			if p.Enabled {
				state = "enabled"
			}
			line := fmt.Sprintf("%-9s %4d  %s/%s", state, p.ID, statusValue(p.Host), statusValue(p.Repository))
			add(p.ID, line, "Polling preference  "+line, "")
		}
		return "Polling     ID  Project", fmt.Sprintf("%d projects", len(d.rows))
	case 2:
		for _, r := range d.data.Runs {
			line := fmt.Sprintf("%5d %-10s #%d %s %s/%s %s", r.ID, statusValue(r.Status), r.Issue, statusValue(r.Repository), statusValue(r.Role), statusValue(r.Agent), elapsed(r.StartedAt, r.EndedAt, d.at))
			add(r.ID, line, fmt.Sprintf("Run %s\nHost %s\nStarted %s", line, statusValue(r.Host), time.Unix(r.StartedAt, 0).UTC().Format(time.RFC3339)), r.Host)
		}
		return "  Run Status     Issue Project Role/Agent Elapsed", fmt.Sprintf("%d runs (latest 100)", len(d.rows))
	}
	running, blocked := 0, 0
	projectWidth := max(8, min(30, width-68))
	for _, t := range d.data.Tasks {
		if !d.all && (t.Cancelled || t.Phase == "Done") {
			continue
		}
		marker := " "
		if t.Status == "running" {
			marker = "*"
		}
		if t.Phase == "Blocked" {
			marker = "!"
		}
		phase := statusValue(t.Phase)
		if t.Cancelled {
			phase = "Cancelled"
		} else if t.Paused {
			phase = "Paused"
		}
		change := "-"
		if t.PullRequest > 0 {
			prefix := "PR#"
			if t.GitLab {
				prefix = "MR!"
			}
			change = fmt.Sprint(prefix, t.PullRequest)
		}
		role := "-"
		if t.RunID != 0 {
			role = statusValue(t.Role) + "/" + statusValue(t.Agent)
		}
		line := fmt.Sprintf("%s%-11s #%-5d %-*s %-16s %-7s %-8s %3d %s", marker, phase, t.Issue, projectWidth, clip(statusValue(t.Repository), projectWidth), role, change, statusValue(t.CIState), t.RepairRounds, elapsed(t.StartedAt, t.EndedAt, d.at))
		if width < 76 {
			line = fmt.Sprintf("%s#%d %s %s %s %s %s %d %s", marker, t.Issue, phase, statusValue(t.Repository), role, change, statusValue(t.CIState), t.RepairRounds, elapsed(t.StartedAt, t.EndedAt, d.at))
		}
		var detail strings.Builder
		writeTask(&detail, t, true)
		details := strings.TrimSpace(detail.String())
		if add(t.ID, line, details, strings.Join([]string{t.Host, t.Repository, t.Status, t.Reason}, " ")) {
			if t.Status == "running" {
				running++
			}
			if t.Phase == "Blocked" {
				blocked++
			}
		}
	}
	header := fmt.Sprintf(" %-11s %-6s %-*s %-16s %-7s %-8s %3s %s", "Phase", "Issue", projectWidth, "Project", "Role/Agent", "PR/MR", "CI", "Fix", "Elapsed")
	if width < 76 {
		header = " Issue Phase Project Role/Agent PR/MR CI Fix Elapsed"
	}
	return header, fmt.Sprintf("%d tasks  * %d running  ! %d blocked", len(d.rows), running, blocked)
}

const dashboardHelp = `1 Tasks   2 Projects   3 Runs
Up/down or k/j   Move or scroll
Enter   Details     Esc   Back / clear filter
/   Filter this view, Enter to apply
a   Include or hide finished tasks
Space   Freeze or resume refresh
?   Toggle help     q   Quit
* Running and ! blocked are recorded states.
Elapsed uses the latest run's start and end, or snapshot time.
Polling shows saved preferences. Only the daemon is verified.`

// Reserve two cells for potentially wide characters.
func clip(s string, width int) string {
	for i, r := range s {
		width--
		if r >= utf8.RuneSelf {
			width--
		}
		if width < 0 {
			return s[:i]
		}
	}
	return s
}

func (d *dashboard) frame(width, height int) string {
	width = max(1, width-1)
	header, count := d.table(width - 2)
	v := &d.views[d.tab]
	v.index = min(v.index, max(0, len(d.rows)-1))
	found := false
	for i, r := range d.rows {
		if r.id == v.id {
			v.index = i
			found = true
			break
		}
	}
	if !found {
		d.detail = false
		v.id = 0
	}
	if len(d.rows) > 0 {
		v.id = d.rows[v.index].id
	}
	state := "OFFLINE"
	if d.online {
		state = fmt.Sprintf("ONLINE (%d enabled)", d.enabled)
	}
	if d.at.IsZero() && !d.failed {
		state = "Connecting..."
	}
	if d.failed {
		state = "STALE | " + state
	}
	if d.frozen {
		state = "FROZEN | " + state
	}
	tabs := []string{"1 Tasks", "2 Projects", "3 Runs"}
	tabs[d.tab] = "[" + tabs[d.tab] + "]"
	if d.issue > 0 {
		count += fmt.Sprintf("  issue #%d", d.issue)
	}
	if d.all && d.tab == 0 {
		count += "  all"
	}
	header = "  " + header
	lines := []string{state + "  Daemon | Recorded runs do not verify agent liveness", strings.Join(tabs, "  "), count, header}
	footer := "Enter details  / filter  a finished  Space freeze  ? help  q quit"
	if v.filter != "" || d.editing {
		footer = "Filter /" + v.filter + "  (Esc clears)"
	}
	n := max(1, height-len(lines)-1)
	switch {
	case d.detail || d.help:
		content := dashboardHelp
		lines[3] = "Help"
		if !d.help {
			content = d.rows[v.index].details
			lines[3] = "Details"
		}
		var body []string
		for _, s := range strings.Split(content, "\n") {
			for len(s) > 0 {
				part := clip(s, max(width, 2))
				body = append(body, part)
				s = s[len(part):]
			}
		}
		d.offset = min(d.offset, max(0, len(body)-n))
		lines = append(lines, body[d.offset:min(len(body), d.offset+n)]...)
		footer = "j/k scroll  Esc back  q quit"
	case len(d.rows) == 0:
		message := "No matches"
		if d.failed {
			message = "Cannot read local database. Retrying..."
		}
		lines = append(lines, message)
	default:
		v.top = max(0, min(v.top, v.index, len(d.rows)-n))
		v.top = max(v.top, v.index-n+1)
		for i := v.top; i < min(len(d.rows), v.top+n); i++ {
			prefix := "  "
			if i == v.index {
				prefix = "> "
			}
			lines = append(lines, prefix+d.rows[i].line)
		}
	}
	if height < 6 {
		lines = []string{state, "Resize terminal | q quit"}
	}
	lines = append(lines, footer)
	var out strings.Builder
	out.WriteString("\x1b[H")
	for i, line := range lines[:min(len(lines), max(1, height))] {
		if i > 0 {
			out.WriteString("\r\n")
		}
		out.WriteString(clip(line, width))
		out.WriteString("\x1b[K")
	}
	out.WriteString("\x1b[J")
	return out.String()
}
