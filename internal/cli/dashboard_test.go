package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode"

	"github.com/rivo/uniseg"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func TestStatusMode(t *testing.T) {
	var buf bytes.Buffer
	for _, once := range []bool{false, true} {
		if _, ok := statusTerminal(&buf, os.Stdout, once); ok {
			t.Fatal("redirected input")
		}
		if _, ok := statusTerminal(os.Stdin, &buf, once); ok {
			t.Fatal("redirected output")
		}
	}
	if _, ok := statusTerminal(os.Stdin, os.Stdout, true); ok {
		t.Fatal("--once")
	}
}

func TestDashboardRefresh(t *testing.T) {
	d := dashboard{}
	u := update{online: true, at: time.Unix(90, 0)}
	u.data.Tasks = []store.TaskStatus{
		{ID: 1, Issue: 1, Phase: "Coding", Status: "running", StartedAt: 30, Repository: "one"},
		{ID: 2, Issue: 2, Phase: "Pending", Repository: "two"},
		{ID: 3, Issue: 3, Phase: "Blocked", Repository: "three", Reason: "permission", Workspace: "work\x1b]8;\a", CoderSession: "abc"},
		{ID: 4, Issue: 4, Phase: "Done", Repository: "four"},
	}
	u.data.Projects = []store.ProjectStatus{{ID: 9, Enabled: true, Repository: "three"}}
	u.data.Runs = []store.RunStatus{{ID: 10, Status: "verified", StartedAt: 10, EndedAt: 12}}
	d.apply(u)
	check := func(keys, want string) {
		t.Helper()
		for _, k := range keys {
			d.key(k)
			d.frame(110, 7)
		}
		frame := d.frame(110, 7)
		if !strings.Contains(frame, want) || strings.Contains(frame, "\x1b]") {
			t.Fatalf("%q missing %q in %q", keys, want, frame)
		}
	}
	check("", "1 attention  1 waiting  1 unverified")
	check("", "! Needs attention")
	check("jj", "01:00")
	if d.views[0].top != 1 {
		t.Fatal("scroll")
	}
	d.apply(u)
	check("", "two")
	if d.views[0].top != 1 {
		t.Fatal("lost scroll")
	}
	check(" ", "Frozen")
	d.apply(update{})
	check(" ", "Connecting")
	d.apply(update{failed: true})
	check("", "Stale")
	check("", "two")
	u.data.Tasks = u.data.Tasks[1:]
	d.apply(u)
	check("", "Live")
	check("k", "! Needs attention")
	check("\r", "permission")
	if got := d.frame(80, 22); !strings.Contains(got, "abc") || strings.Contains(got, "\x1b]") {
		t.Fatal(got)
	}
	u.data.Tasks = u.data.Tasks[1:1]
	d.apply(u)
	check("", "No matches")
	if d.detail {
		t.Fatal("disappeared detail")
	}
	check("2", "enabled")
	check("3", "verified")
	check("?", "Help")
	check("\x1b1", "No matches")
	u.data.Tasks = append(u.data.Tasks, store.TaskStatus{ID: 8, Phase: "Done", Repository: "four"})
	d.apply(u)
	check("A", "four")
	check("", "A Open")
	check("A", "No matches")
	check("A", "four")
	check("/missing\r", "No matches")
	check("\x1b", "four")
	for _, size := range []int{0, 1, 6, 20, 60} {
		d.frame(size, size)
	}
}

type testScreen struct {
	strings.Builder
	key            rune
	fail, restored bool
}

func (s *testScreen) enter() (func() error, error) {
	return func() error { s.restored = true; return nil }, nil
}

func (s *testScreen) pendingInput() (bool, error) { return false, nil }

func (s *testScreen) size() (int, int, error) { return 80, 24, nil }

func (s *testScreen) write(v string) error { _, err := s.WriteString(v); return err }

func (s *testScreen) read(int) (rune, error) {
	if s.fail {
		return 0, errors.New("read")
	}
	return s.key, nil
}

func TestDashboardCleanup(t *testing.T) {
	for _, k := range []rune{'q', 3, 0} {
		s := &testScreen{key: k, fail: k == 0}
		joined := make(chan struct{})
		err := runDashboard(t.Context(), s, dashboard{}, func(ctx context.Context) update {
			<-ctx.Done()
			close(joined)
			return update{}
		})
		if (err != nil) != s.fail || !s.restored || !strings.HasSuffix(s.String(), "\x1b[?25h\x1b[?1049l") {
			t.Fatalf("%q %v", s.String(), err)
		}
		select {
		case <-joined:
		default:
			t.Fatal("pending read")
		}
	}
}

type timedScreen struct {
	testScreen
	ticks int
}

func (s *timedScreen) read(int) (rune, error) {
	time.Sleep(500 * time.Millisecond)
	s.ticks++
	switch s.ticks {
	case 6, 11:
		return ' ', nil
	case 13:
		return 'q', nil
	}
	return 0, nil
}

func TestDashboardCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var reads []time.Duration
		s := &timedScreen{}
		err := runDashboard(t.Context(), s, dashboard{}, func(context.Context) update {
			reads = append(reads, time.Since(start))
			return update{online: len(reads) != 2, at: time.Now()}
		})
		// Freeze at 3s, skip the fourth second and reload on resume.
		want := []time.Duration{0, 2 * time.Second, 5500 * time.Millisecond}
		if err != nil || !slices.Equal(reads, want) || !strings.Contains(s.String(), "Offline") || !strings.Contains(s.String(), "Frozen") || !strings.Contains(s.String(), "Live") {
			t.Fatalf("reads %v, error %v, display %q", reads, err, s.String())
		}
	})
}

func TestControlGuidance(t *testing.T) {
	task := store.TaskStatus{ID: 7, ProjectID: 1, Issue: 42, Version: 12, Phase: "Blocked", Role: "Coder", PullRequest: 3, Status: "blocked", Reason: store.StartupResumeSession, RunID: 5, Revision: strings.Repeat("a", 40), RetryRepair: true}
	check := func(want, avoid string) {
		t.Helper()
		tasks := []store.TaskStatus{task}
		d := dashboard{all: true}
		d.apply(update{data: store.Dashboard{Tasks: tasks}})
		d.frame(110, 24)
		d.key('\r')
		for _, out := range []string{formatStatus(tasks, true, 42), d.frame(110, 24)} {
			if !strings.Contains(out, want) || strings.Contains(out, avoid) {
				t.Fatal(out)
			}
		}
	}
	check("--retry-repair 5.12@", "--retry-coding")
	check("batonic task pause 1.42.7.12", "task resume")
	task.Paused = true
	check("batonic task resume 1.42.7.12", "--retry-")
	task.Reason, task.RetryRepair = "termination_unconfirmed", false
	check("Manual recovery", "task resume")
	task.Paused, task.Cancelled = false, true
	check("(cancelled)", "batonic task")
}

func (d *dashboard) frame(w, h int) string { return strings.Join(d.lines(w, h), "\n") }

func overview() update {
	return update{online: true, at: time.Unix(36000, 0), Activity: ipc.Activity{Active: []string{"first", "second"}}, data: store.Dashboard{
		Projects: []store.ProjectStatus{{ID: 1, Host: "github.com", Repository: "org/工具e\u0301"}, {ID: 2, Host: "gitlab.com", Repository: "org/工具e\u0301"}},
		Tasks: []store.TaskStatus{
			{ID: 1, ProjectID: 1, Issue: 117, Host: "github.com", Repository: "org/工具e\u0301", Phase: "RunningReview", Role: "Reviewer", Agent: "Codex", Activity: "first", RunID: 116, StartedAt: 35874, Status: "running", PullRequest: 118, CIState: "passed", HeadSHA: "af2dfe62"},
			{ID: 2, ProjectID: 2, Issue: 117, Host: "gitlab.com", Repository: "org/工具e\u0301", GitLab: true, Phase: "Coding", Role: "Coder", Activity: "second", RunID: 110, StartedAt: 35508, Status: "running"},
			{ID: 3, ProjectID: 2, Issue: 106, Host: "gitlab.com", Repository: "org/工具e\u0301", GitLab: true, Phase: "Blocked", Reason: "permission", PullRequest: 112, StartedAt: 20, EndedAt: 3621, RunID: 90},
			{ID: 4, ProjectID: 1, Issue: 107, Host: "github.com", Repository: "org/工具e\u0301", Phase: "Reviewing", HeadSHA: "abcd", CIState: "pending"},
			{ID: 5, ProjectID: 1, Issue: 83, Host: "github.com", Repository: "org/工具e\u0301", Phase: "AwaitingMerge", Review: "approved", HeadSHA: "abcd", CIState: "passed"},
		}, Runs: []store.RunStatus{{TaskID: 1, ID: 113, Role: "Coder", StartedAt: 35550, EndedAt: 35870}},
	}}
}

func TestOverviewFrames(t *testing.T) {
	d := dashboard{}
	d.apply(overview())
	d.views[0].id = 1
	full := d.lines(120, 32)
	for _, want := range []string{"All projects", "1 attention  2 running  1 waiting  1 ready", "P1 github.com", "P2 gitlab.com", "⠋ Reviewing", "⠼ Coding", "!112", "01:00:01", "Approved", "Coder ended", "Reviewer started", "af2dfe6"} {
		if !strings.Contains(strings.Join(full, "\n"), want) {
			t.Fatal(want, full)
		}
	}
	for _, width := range []int{120, 100, 80, 40, 19, 1} {
		lines := d.lines(width, 24)
		if len(lines) != 24 {
			t.Fatal(width, len(lines))
		}
		for _, line := range lines {
			if uniseg.StringWidth(line) != width {
				t.Fatalf("%d: %q", width, line)
			}
		}
		if strings.Contains(lines[3], "REVIEW") != (width == 120) || strings.Contains(lines[3], "PR/MR") != (width >= 100) {
			t.Fatal(lines[3])
		}
		if width >= 80 && (!strings.Contains(lines[5], "02:06") || !strings.Contains(lines[23], "q Quit")) {
			t.Fatal(lines)
		}
	}
	if pad("工具e\u0301X", 5) != "工具e\u0301" {
		t.Fatal("split grapheme")
	}
	for i, g := range []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏") {
		d.tick = i
		if !strings.Contains(d.lines(120, 32)[5], string(g)+" Reviewing") {
			t.Fatal(i)
		}
	}
	if delta := redraw(full, d.lines(120, 32)); strings.Count(delta, "\x1b[") != 2 {
		t.Fatal(delta)
	}
	d.key(' ')
	frozen := d.frame(120, 32)
	d.apply(update{})
	if !strings.Contains(frozen, "Frozen") || strings.ContainsAny(frozen, "⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏") || d.frame(120, 32) != frozen {
		t.Fatal(frozen)
	}
	d.key(' ')
	if !strings.Contains(d.frame(120, 32), "Unverified") {
		t.Fatal("resumed without evidence")
	}
	for _, frame := range []string{strings.Join(full, "\n"), frozen} {
		for _, line := range strings.Split(frame, "\n") {
			if strings.TrimSpace(line) != "" {
				t.Log(strings.TrimRight(line, " "))
			}
		}
	}
}

func TestOverviewEvidence(t *testing.T) {
	for _, mode := range []string{"offline", "stale", "saved", "paused", "cancelled", "blocked", "finished", "reduced", "ascii", "wrong role"} {
		d := dashboard{all: true}
		u := overview()
		u.data.Tasks = u.data.Tasks[:1]
		task := &u.data.Tasks[0]
		switch mode {
		case "offline":
			u.online = false
		case "stale":
			d.apply(u)
			u.failed = true
		case "saved":
			u.Active = nil
		case "paused":
			task.Paused = true
		case "cancelled":
			task.Cancelled = true
		case "blocked":
			task.Phase = "Blocked"
		case "finished":
			task.EndedAt = 36000
		case "reduced":
			d.reduced = true
		case "ascii":
			d.ascii = true
		case "wrong role":
			task.Role = "Coder"
		}
		d.apply(u)
		frame := d.frame(120, 32)
		if d.moving || strings.Contains(frame, "⠋") {
			t.Fatal(mode, frame)
		}
	}
	if ci(store.TaskStatus{CIState: "passed"}) != "—" || ci(store.TaskStatus{HeadSHA: "old", Reason: "head_changed", CIState: "passed"}) != "—" {
		t.Fatal("stale CI")
	}
}

func TestOverviewColors(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	if terminalTheme().color {
		t.Fatal("NO_COLOR")
	}
	d := dashboard{theme: theme{known: true, trueColor: true, color: true}}
	d.apply(overview())
	for _, fill := range []string{"25;52;54", "224;241;241"} {
		line := d.lines(120, 32)[4]
		if !strings.Contains(line, "\x1b[48;2;"+fill+"m") || !strings.HasSuffix(line, "\x1b[0m") {
			t.Fatal(line)
		}
		d.light = true
	}
	d.known = false
	if strings.Contains(d.frame(80, 24), "48;2") {
		t.Fatal("unknown background")
	}
}

type animationScreen struct {
	testScreen
	start           time.Time
	frozen, resumed bool
}

func (s *animationScreen) size() (int, int, error) {
	if time.Since(s.start) < time.Second {
		return 120, 32, nil
	}
	return 80, 24, nil
}

func (s *animationScreen) read(ms int) (rune, error) {
	time.Sleep(time.Duration(ms) * time.Millisecond)
	elapsed := time.Since(s.start)
	switch {
	case elapsed >= 3500*time.Millisecond:
		return 'q', nil
	case elapsed >= 2500*time.Millisecond && !s.resumed:
		s.resumed = true
		return ' ', nil
	case elapsed >= 2100*time.Millisecond && !s.frozen:
		s.frozen = true
		return ' ', nil
	}
	return 0, nil
}

func TestAnimationCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &animationScreen{start: time.Now()}
		reads := 0
		err := runDashboard(t.Context(), s, dashboard{}, func(context.Context) update {
			reads++
			u := overview()
			if reads == 2 {
				time.Sleep(800 * time.Millisecond)
				u.data.Tasks[0].Repository = "discard-me"
			}
			u.at = time.Now()
			u.data.Tasks[0].StartedAt = s.start.Unix() - 126
			return u
		})
		output := s.String()
		if err != nil || reads != 3 || strings.Contains(output, "discard-me") || !strings.Contains(output, "02:07") || !strings.Contains(output, "⠙ Reviewing") || !strings.Contains(output, "\x1b[24;1H↑ Prev") || !s.restored {
			t.Fatalf("reads %d, error %v, display %q", reads, err, output)
		}
	})
}

func TestDashboardCellSafety(t *testing.T) {
	u := overview()
	payload := "工具e\u0301⸻\x1b[2J\x1b]8;;x\a\r\n\u009b\u202e"
	u.data.Tasks[0].Repository = payload
	u.data.Tasks[0].Workspace = payload
	u.data.Tasks[0].ReviewerSession = payload
	u.data.Projects[0].Host = payload
	u.data.Runs[0].Agent = payload
	sgr := regexp.MustCompile("\x1b\\[[0-9;]+m")
	for _, color := range []bool{false, true} {
		d := dashboard{theme: theme{color: color, known: true, trueColor: true}}
		d.apply(u)
		for _, key := range []rune{'1', '\r', '2', '\r', '3', '\r'} {
			d.key(key)
			for _, width := range []int{120, 100, 80, 49, 20, 2, 1} {
				for _, line := range d.lines(width, 32) {
					plain := line
					if color {
						if !strings.HasSuffix(line, "\x1b[0m") {
							t.Fatalf("missing reset %q", line)
						}
						plain = sgr.ReplaceAllString(line, "")
					}
					if uniseg.StringWidth(plain) != width || strings.IndexFunc(plain, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
						t.Fatalf("width %d, unsafe or misaligned line %q", width, line)
					}
				}
			}
		}
	}
}

func TestRecoveryOverview(t *testing.T) {
	for _, tc := range []struct {
		reason, label, guidance string
		paused                  bool
	}{
		{"authorization", "! Needs attention", "reason authorization", false},
		{"termination_unconfirmed", "! Needs attention", "Manual recovery", true},
		{"interrupted", "! Needs attention", "--resume-session 116.7@", false},
	} {
		u := overview()
		task := &u.data.Tasks[0]
		task.Status, task.Phase, task.Reason, task.Paused = "blocked", "Blocked", tc.reason, tc.paused
		task.ResumeSession, task.Version, task.Revision = tc.reason == "interrupted", 7, strings.Repeat("a", 40)
		d := dashboard{}
		d.apply(u)
		frame := d.frame(120, 32)
		if !strings.Contains(frame, tc.label) || !strings.Contains(frame, "→ "+tc.reason) {
			t.Fatal(frame)
		}
		d.key('\r')
		detail := d.frame(120, 32)
		if !strings.Contains(detail, tc.guidance) || !strings.Contains(detail, "Control key 1.117.1.7") {
			t.Fatal(detail)
		}
	}
}

func TestASCIIDashboardPreservesValues(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	for _, term := range []string{"linux", "dumb"} {
		t.Setenv("TERM", term)
		u := overview()
		task := &u.data.Tasks[0]
		task.Repository = "org/team·one"
		task.Workspace = "/tmp/team·one/workspaces"
		task.CoderSession = "run─42"
		task.ReviewerSession = "review→✓"
		d := dashboard{theme: terminalTheme()}
		d.apply(u)
		d.views[0].id = 1
		check := func(want ...string) {
			t.Helper()
			frame := d.frame(120, 32)
			for _, s := range want {
				if !strings.Contains(frame, s) {
					t.Fatalf("%s missing %q in %s", term, s, frame)
				}
			}
		}
		check(">> batonic", "> #117", task.Repository, "* Reviewing", "k Prev", "| Coder started", "+ Reviewer started")
		d.key('\r')
		check(">> batonic", "* Live", ">1 Tasks", "--------", task.Workspace, task.CoderSession, task.ReviewerSession)
	}
}

func TestRunningFilterUsesRecordedStatus(t *testing.T) {
	u := overview()
	u.data.Runs = []store.RunStatus{{ID: 116, TaskID: 1, Role: "Reviewer", Status: "running"}, {ID: 88, Status: "running"}, {ID: 87, Status: "verified"}}
	d := dashboard{}
	d.apply(u)
	for _, k := range "3/running\r" {
		d.key(k)
	}
	frame := d.frame(120, 32)
	if len(d.rows) != 2 || !strings.Contains(frame, "● Active") || !strings.Contains(frame, "? Unverified") {
		t.Fatal(frame)
	}
}

func TestTaskColumnFrames(t *testing.T) {
	sgr := regexp.MustCompile("\x1b\\[[0-9;]+m")
	for _, ascii := range []bool{false, true} {
		d := dashboard{theme: theme{ascii: ascii, color: true, trueColor: true, known: true}}
		mark, spinner, next, coder, dash := "…", "⠋", "⠙", "⠼", "—"
		if ascii {
			mark, spinner, next, coder, dash = "...", "*", "*", "*", "-"
		}
		for _, width := range []int{120, 100, 80, 120} {
			u := overview()
			tasks := u.data.Tasks
			tasks[0].Agent = "claude"
			tasks[1].Agent = "pi"
			tasks[2].Agent, tasks[2].Title = "Local 7", "Short"
			tasks[3].RunID, tasks[3].Agent, tasks[3].EndedAt = 99, "codex", 35999
			tasks[3].Title = "Waiting for checks"
			// Account for the project prefix and place a wide grapheme across the cut.
			cells := map[int]int{120: 38, 100: 29, 80: 27}[width]
			prefix := strings.Repeat("a", cells-3-uniseg.StringWidth(mark)-1)
			tasks[4].Title = prefix + "zoverflow"
			tasks[0].Title = prefix + "👩‍💻 hidden-tail"
			tasks[1].Title = strings.Repeat("b", cells-6) + "工e\u0301"
			d.tick = 0
			d.views[0].id = 1
			d.apply(u)
			lines := d.lines(width, 32)
			plain := func(i int) string { return sgr.ReplaceAllString(lines[i], "") }
			header := plain(3)
			phaseAt, clientAt := strings.Index(header, "PHASE"), strings.Index(header, "CLIENT")
			if phaseAt != 10+cells+2 || clientAt != phaseAt+18 {
				t.Fatalf("unexpected columns %q", header)
			}
			check := func(i, col int, want string) {
				t.Helper()
				row := plain(i)
				before, found := fit(row, col)
				if found != col || !strings.HasPrefix(row[len(before):], want) || uniseg.StringWidth(row) != width {
					t.Fatalf("width %d ascii %t: want %q at %d in %q", width, ascii, want, col, row)
				}
			}
			check(5, 0, d.ui("▸ ")+"#117    P1 "+prefix+mark+"   "+spinner+" Reviewing")
			check(6, 10, "P2 "+tasks[1].Title+"  "+coder+" Coding")
			check(4, 10, "P2 Short ")
			check(7, phaseAt, d.ui("◷ Waiting CI"))
			check(8, 10, "P1 "+prefix+"z"+mark+"  "+d.ui("✓ Ready"))
			for i, name := range []string{"Local 7", "Claude Code", "Pi", "Codex", dash} {
				check(i+4, clientAt, name+" ")
			}
			d.tick++
			lines = d.animate(lines, width)
			check(5, phaseAt-3, "   "+next+" Reviewing")
			check(5, clientAt, "Claude Code ")
			d.apply(u)
			lines = d.lines(width, 32)
			check(5, clientAt, "Claude Code ")
		}
	}
}

func TestTaskTitleFilterAndDetails(t *testing.T) {
	u := overview()
	task := &u.data.Tasks[0]
	task.Title = "Expose run history and actionable blocking reasons"
	task.Agent = "claude"
	d := dashboard{}
	d.apply(u)
	for _, key := range "/blocking\r" {
		d.key(key)
	}
	frame := d.frame(60, 24)
	if len(d.rows) != 1 || !strings.Contains(frame, "P1 Expose run histo…  ⠋") ||
		strings.Contains(frame, "CLIENT") || !strings.Contains(frame, "Reviewer / Claude Code") {
		t.Fatal(frame)
	}
	d.key('\r')
	details := d.frame(60, 32)
	if !strings.Contains(details, task.Title) || !strings.Contains(details, "Claude Code") {
		t.Fatal(details)
	}
}

func TestBetweenTurnFrames(t *testing.T) {
	for _, label := range []string{"Reviewing", "Coding", "Repairing"} {
		u := overview()
		u.data.Tasks = u.data.Tasks[:1]
		task := &u.data.Tasks[0]
		if label != "Reviewing" {
			task.Phase, task.Role = label, "Coder"
		}
		u.data.Runs = []store.RunStatus{{ID: task.RunID, TaskID: task.ID, Role: task.Role, Status: "running"}, {ID: task.RunID - 1, TaskID: task.ID, Role: task.Role, Status: "running"}}
		d := dashboard{}
		ids := []string{task.Activity}
		for _, step := range []struct {
			sample     ipc.Activity
			phase, run string
			moves      bool
		}{
			{ipc.Activity{Active: ids}, label, "Active", true},
			{ipc.Activity{Verifying: ids}, "Verifying", "Verifying", false},
			{ipc.Activity{Waiting: ids}, label, label, false},
			{ipc.Activity{Active: ids}, label, "Active", true},
			{ipc.Activity{Verifying: []string{"other-generation"}}, "Unverified", "Unverified", false},
			{ipc.Activity{}, "Unverified", "Unverified", false},
		} {
			u.Activity = step.sample
			d.apply(u)
			d.tab = 0
			for _, width := range []int{24, 40, 80, 120} {
				lines := d.lines(width, 24)
				if !strings.Contains(lines[4], step.phase) || uniseg.StringWidth(lines[4]) != width || d.moving != step.moves {
					t.Fatal(label, width, lines[4], d.moving)
				}
			}
			d.detail = true
			if frame := d.frame(100, 24); !strings.Contains(strings.ToLower(frame), strings.ToLower(step.phase)) || strings.Contains(frame, "waiting for next turn") != (step.sample.Waiting != nil) {
				t.Fatal(frame)
			}
			d.detail = false
			d.tab = 2
			lines := d.lines(40, 24)
			if !strings.Contains(lines[4], step.run) || !strings.Contains(lines[5], "Unverified") {
				t.Fatal(lines)
			}
		}
	}
}

func TestExpiredActivityResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &timedScreen{}
		err := runDashboard(t.Context(), s, dashboard{}, func(context.Context) update {
			u := overview()
			u.at = time.Now().Add(-4 * time.Second)
			u.Activity = ipc.Activity{Verifying: []string{"first"}, Waiting: []string{"second"}}
			return u
		})
		if err != nil || !strings.Contains(s.String(), "Stale") || !strings.Contains(s.String(), "Unverified") || strings.Contains(s.String(), "Verifying") {
			t.Fatal(err, s.String())
		}
	})
}

func TestCombinedRevisionActions(t *testing.T) {
	u := overview()
	u.data.Tasks = u.data.Tasks[:1]
	task := &u.data.Tasks[0]
	task.Phase, task.Status, task.Reason = "Blocked", "blocked", "merge_conflict"
	task.Review, task.CIState, task.Mergeability = "changes requested", "failed", "conflict"
	d := dashboard{}
	d.apply(u)
	views := []string{d.frame(120, 32), d.frame(70, 24), formatStatus(u.data.Tasks, false, 0), formatStatus(u.data.Tasks, false, task.Issue)}
	d.key('\r')
	views = append(views, d.frame(120, 42))
	for _, view := range views {
		for _, want := range []string{"Merge conflict - inspect target", "Changes requested - address review", "CI failed - inspect failed checks"} {
			if !strings.Contains(view, want) {
				t.Fatalf("missing %q in %s", want, view)
			}
		}
	}
	task.CIState = "infrastructure"
	if got := formatStatus(u.data.Tasks, false, 0); strings.Contains(got, "failed checks") || !strings.Contains(got, "check service") {
		t.Fatal(got)
	}
}
