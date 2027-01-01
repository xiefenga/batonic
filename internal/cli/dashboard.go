package cli

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

type update struct {
	mergeEnabled             map[int64]bool
	data                     store.Dashboard
	online, failed, controls bool
	ipc.Activity
	at time.Time
}

type cursor struct {
	id         int64
	index, top int
	filter     string
}

type dashboard struct {
	home, notice              string
	confirm, request, preview *taskAction
	confirmReady, busy        bool
	update
	theme
	now                                time.Time
	tick                               int
	offsets                            map[int64]int
	animated                           []int
	moving, ticking, resuming          bool
	issue                              int64
	all, frozen, detail, help, editing bool
	tab, offset                        int
	views                              [3]cursor
	rows                               []dashboardRow
}

type dashboardRow struct {
	id            int64
	line, details string
	task          *store.TaskStatus
	state         phase
	screenLine    int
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
	d.resuming = false
	d.now = u.at
	next := make(map[int64]int)
	// Anchor the sequence to a surviving task, even when new rows precede it.
	offset, preceding := 0, 0
	for _, t := range u.data.Tasks {
		if !d.prompting(t) {
			continue
		}
		if old, ok := d.offsets[t.ID]; ok {
			offset = (old + preceding*6) % 10
			break
		}
		preceding++
	}
	for _, t := range u.data.Tasks {
		if d.prompting(t) {
			next[t.ID] = offset
			offset = (offset + 4) % 10
		}
	}
	d.offsets = next
}

func (d *dashboard) key(k rune) bool {
	v := &d.views[d.tab]
	if k == 3 {
		return true
	}
	if d.preview != nil && k != 'm' && k != 'a' && k != 'y' {
		d.preview = nil
		d.notice = "Preview cancelled."
	}
	if d.confirm != nil {
		if k == 'q' {
			return true
		}
		d.confirmKey(k)
		return false
	}
	if !d.busy && k != 0 && k != 'y' {
		d.notice = ""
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
	case 'p', 'x', 'o', 'g', 'm', 'a':
		if !d.help {
			for _, a := range d.actions() {
				if k != a.key {
					continue
				}
				if a.url != "" || (a.key == 'm' || a.key == 'a') {
					d.request = &a
				} else {
					d.confirm = &a
					d.confirmReady = false
					d.offset = 0
				}
			}
		}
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
	case 'A':
		d.all = !d.all
	case ' ':
		d.frozen = !d.frozen
		d.resuming = !d.frozen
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

const dashboardHelp = `1 Tasks   2 Projects   3 Runs
Up/down or k/j   Move or scroll
Enter   Details     Esc   Back / clear filter
/   Filter this view, Enter to apply
A   Include or hide finished tasks
Space   Freeze or resume display
a   Preview task auto-merge opt-in or withdrawal, y confirms, Esc cancels
m   Preview merge when available, y confirms once, Esc cancels
?   Toggle help     q   Quit
● Active daemon prompt   ◷ Verifying platform evidence
? Unverified record   ! Needs input or attention
Run time uses the latest run's start and end or snapshot time.
Only confirmed runs advance between reads.
Polling shows saved preferences. Events use UTC.
Set BATONIC_REDUCED_MOTION=1 for static markers.`

func (d *dashboard) selectRow() {
	v := &d.views[d.tab]
	v.index = min(v.index, max(0, len(d.rows)-1))
	for i, r := range d.rows {
		if r.id == v.id {
			v.index = i
			return
		}
	}
	d.detail = false
	v.id = 0
	if len(d.rows) > 0 {
		v.id = d.rows[v.index].id
	}
}

func (d *dashboard) banner(w int) string {
	state, detail := d.paint(amber, d.ui("○ Offline")), "  Local snapshot"
	switch {
	case d.frozen:
		state, detail = d.paint(amber, d.ui("Ⅱ Frozen")), "  View paused"
	case d.failed:
		state, detail = d.paint(amber, "! Stale"), "  Retrying"
	case d.resuming || d.at.IsZero():
		state, detail = d.ui("○ Connecting…"), ""
	case d.online:
		state, detail = d.paint(mint, d.ui("● Live")), d.ui("  Daemon · 2s")
	}
	if d.notice != "" {
		return state + "  " + d.paint(amber, d.notice)
	}
	scope := "All projects"
	if len(d.data.Projects) == 1 {
		p := d.data.Projects[0]
		scope = project(p.Host, p.Repository)
	}
	if d.issue > 0 && d.tab != 1 {
		scope = fmt.Sprintf(d.ui("#%d · %s"), d.issue, scope)
	}
	if d.all && d.tab == 0 {
		scope = d.ui("All tasks · ") + scope
	}
	return align(d.paint(mint, d.ui("❯❯ "))+d.bold("batonic")+d.paint(muted, "  /  "+scope), state+detail, w)
}

func (d *dashboard) footer(w int) string {
	if d.confirm != nil {
		if d.confirmReady {
			return "y Yes  Esc Back  j/k Scroll"
		}
		return "j Scroll  Esc Back"
	}
	keys := []string{"↑ Prev", "↓ Next", "↵ Details", "/ Filter"}
	if d.tab == 0 {
		if d.all {
			keys = append(keys, "A Open")
		} else {
			keys = append(keys, "A All")
		}
	}
	if d.frozen {
		keys = append(keys, "Space Resume")
	} else {
		keys = append(keys, "Space Freeze")
	}
	keys = append(keys, "? Help")
	if d.help || d.detail {
		keys = []string{"j/k Scroll", "Esc Back"}
	}
	if d.editing {
		return d.paint(mint, "Filter /") + d.views[d.tab].filter + "  (Esc clears)"
	}
	if !d.help {
		if actions := d.actionKeys(); len(actions) > 0 {
			if w < 44 {
				for i, key := range actions {
					actions[i] = key[:1]
				}
			}
			if w < 112 && !d.detail || w < 60 {
				keys = []string{"? Help"}
			}
			keys = append(actions, keys...)
		}
	}
	for i, key := range keys {
		k, label, _ := strings.Cut(key, " ")
		keys[i] = d.paint(mint, d.ui(k)) + d.paint(muted, " "+label)
	}
	return align(strings.Join(keys, "  "), d.paint(mint, "q")+d.paint(muted, " Quit"), w)
}

func (d *dashboard) details(width, n int) []string {
	content := d.ui(dashboardHelp)
	if d.confirm != nil {
		content = d.confirm.prompt()
	} else if !d.help {
		r := d.rows[d.views[d.tab].index]
		content = r.details
		if r.task != nil {
			t := *r.task
			t.Agent = d.taskClient(t)
			if t.Title != "" {
				content = store.DisplayTitle(t.Title) + "\n"
			}
			if r.state.group == "running" {
				if slices.Contains(d.Waiting, t.Activity) {
					t.Status = "running (waiting for next turn)"
				}
			} else if t.Status == "running" {
				t.Status = "running (unverified)"
			}
			var b strings.Builder
			r.task = &t
			d.writeTask(&b, r, true)
			content += strings.TrimSpace(b.String())
		}
	}
	if d.confirm == nil {
		if keys := d.actionKeys(); len(keys) > 0 {
			content = strings.Join(keys, "  ") + "\n" + content
		}
	}
	var body []string
	for _, s := range strings.Split(content, "\n") {
		for len(s) > 0 {
			part, _ := fit(s, width)
			if part == "" {
				// Even a single grapheme can exceed a narrow terminal.
				_, s, _, _ = uniseg.FirstGraphemeClusterInString(s, -1)
				body = append(body, "?")
				continue
			}
			body = append(body, part)
			s = s[len(part):]
		}
	}
	d.offset = min(d.offset, max(0, len(body)-n))
	d.confirmReady = d.confirm != nil && n+d.offset >= len(body) && n > 0
	return body[d.offset:min(len(body), d.offset+n)]
}

func (d *dashboard) lines(width, height int) []string {
	w, h := max(1, width), max(1, height)
	d.moving, d.ticking = false, false
	d.animated = d.animated[:0]
	count := d.table()
	d.selectRow()
	if d.preview != nil {
		view := *d
		view.busy = false
		if !slices.Contains(view.actions(), *d.preview) {
			d.preview = nil
			d.notice = "Stale selection: preview cancelled."
		}
	}
	if d.confirm != nil && !slices.Contains(d.actions(), d.confirm.snapshot()) {
		d.confirm = nil
		d.notice = "Stale selection: no control sent."
		d.offset = 0
	}
	v := &d.views[d.tab]
	tabs := []string{"1 Tasks", "2 Projects", "3 Runs"}
	tabs[d.tab] = d.paint(mint, d.ui("▸")+d.bold(tabs[d.tab]))
	nav := strings.Join(tabs, "  ")
	if v.filter != "" {
		count = "/" + v.filter + "  " + count
	}
	if w < 78 {
		count = ""
		if v.filter != "" && w > 36 {
			count, _ = fit("/"+v.filter, w-34)
		}
	}
	if w >= 78 {
		if _, size := fit(count, 1<<20); size > w-34 {
			count = strings.ReplaceAll(count, "  ", " ")
			if _, size = fit(count, 1<<20); size > w-34 {
				count, _ = fit(count, w-35)
				count += d.ui("…")
			}
		}
	}
	ruleLine := d.paint(rule, strings.Repeat(d.ui("─"), w))
	var lines []string
	add := func(bg int, s string) { lines = append(lines, d.line(bg, s, w)) }
	if h >= 4 {
		add(bar, d.banner(w))
	}
	if h >= 5 {
		add(canvas, align(nav, count, w))
	}
	if h >= 6 {
		add(canvas, ruleLine)
	}
	if h >= 7 {
		header := []string{"", "Polling       ID  Project", "  Run Status       Issue Project Role/Agent Elapsed"}[d.tab]
		if d.tab == 0 {
			header = d.taskLine(dashboardRow{}, w-2, false)
		}
		if d.detail {
			header = "Details"
		}
		if d.help {
			header = "Help"
		}
		if d.confirm != nil {
			header = "Confirm task control"
		}
		add(canvas, d.paint(muted, "  "+header))
	}
	n := max(1, h-len(lines)-1)
	switch {
	case d.detail || d.help || d.confirm != nil:
		for _, s := range d.details(w, n) {
			add(canvas, s)
		}
	case len(d.rows) == 0:
		message := "No matches"
		if d.failed {
			message = "Cannot read local database. Retrying..."
		}
		add(canvas, message)
	default:
		var summary []string
		if d.tab == 0 && n >= 6 {
			summary = d.summary(d.rows[v.index], w, n >= 13)
			summary = summary[:min(len(summary), n-2)]
			n -= len(summary) + 1
		}
		twoLines := d.tab == 0 && w < 50 && n >= 2
		if twoLines {
			n /= 2
		}
		v.top = max(0, min(v.top, v.index, len(d.rows)-n))
		v.top = max(v.top, v.index-n+1)
		for i := v.top; i < min(len(d.rows), v.top+n); i++ {
			r := &d.rows[i]
			if r.state.group == "running" && !d.frozen {
				r.screenLine = len(lines)
				d.animated = append(d.animated, i)
			}
			line, bg := d.rowLine(*r, w, i == v.index)
			add(bg, line)
			if twoLines {
				t := r.task
				add(bg, "  "+d.issueCell(d.issueTitle(*t), max(0, w-2)))
			}
		}
		if len(summary) > 0 {
			for len(lines) < h-len(summary)-2 {
				add(canvas, "")
			}
			add(canvas, ruleLine)
			for _, s := range summary {
				add(canvas, s)
			}
		}
	}
	for len(lines) < h-1 {
		add(canvas, "")
	}
	if len(lines) < h {
		add(bar, d.footer(w))
	}
	return lines
}

func (d *dashboard) rowLine(r dashboardRow, w int, selected bool) (string, int) {
	prefix, bg := "  ", canvas
	if selected {
		prefix, bg = d.paint(mint, d.ui("▸ ")), selection
	}
	line := r.line
	if r.task != nil {
		line = d.taskLine(r, w-2, selected)
	}
	return prefix + line, bg
}

// Clock ticks only touch visible active rows. Filtering and layout run on
// input, resize or data changes.
func (d *dashboard) animate(previous []string, w int) []string {
	lines := slices.Clone(previous)
	for _, i := range d.animated {
		r := d.rows[i]
		r.state = d.phase(*r.task)
		line, bg := d.rowLine(r, w, i == d.views[0].index)
		lines[r.screenLine] = d.line(bg, line, w)
	}
	return lines
}
