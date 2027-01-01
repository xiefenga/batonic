package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

func TestStatusCommand(t *testing.T) {
	home := filepath.Join(t.TempDir(), "secret-home")
	t.Setenv("BATONIC_HOME", home)
	t.Setenv("PATH", "")
	check := func(args string, fail bool, want string) {
		t.Helper()
		var out, diag bytes.Buffer
		err := Execute(t.Context(), strings.Fields("status "+args), "test", &out, &diag)
		result, unexpected := out.String(), diag.String()
		if fail {
			result, unexpected = unexpected, result
		}
		if (err != nil) != fail || unexpected != "" || result == "" || strings.Contains(result, "secret") || !strings.Contains(result, want) {
			t.Fatalf("%q: %v stdout=%q stderr=%q", args, err, out.String(), diag.String())
		}
	}
	check("--help", false, "--issue")
	check("--history --issue 42 --limit 1", false, "No matching")
	for _, arg := range []string{"--limit 1", "--history --limit 0", "--history --limit 101", "--history --limit secret", "--history --all"} {
		check(arg, true, "")
	}
	check("", false, "No unfinished")
	check("--once", false, "No unfinished")
	check("--all", false, "No local tasks")
	check("--issue 42", false, "#42")
	for _, args := range []string{"secret", "--secret", "--issue secret", "--issue", "--issue -1", "--issue 0", "--issue 9223372036854775808"} {
		check(args, true, "")
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created home")
	}
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "batonic.db"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	check("", true, "Cannot read local status")
}

func TestFormatStatus(t *testing.T) {
	tasks := []store.TaskStatus{
		{Host: "github.com", Repository: "org/repo", Issue: 42, Phase: "Blocked",
			PullRequest: 7, CIState: "failed", CIDetail: "Windows cancelled, optional, ignored", RepairRounds: 1, Reason: "permission",
			RunID: 10, Role: "Reviewer", Agent: "codex", Status: "blocked", StartedAt: 1,
			Workspace: "/work", CoderSession: "thread-123", ReviewerSession: "thread-456"},
		{Host: "gitlab.com", Repository: "group/project", Issue: 42, GitLab: true, PullRequest: 8, Phase: "Reviewing"},
	}
	summary := formatStatus(tasks, false, 0)
	for _, want := range []string{"Local snapshot", "github.com/org/repo#42", "Blocked", "PR #7", "CI failed", "Windows cancelled, optional, ignored", "repairs 1", "reason permission", "Run 10  Reviewer  codex  blocked  started 1970-01-01T00:00:01Z", "MR !8", "No runs recorded"} {
		if !strings.Contains(summary, want) {
			t.Errorf("missing %q in %s", want, summary)
		}
	}
	if strings.Contains(summary, "thread-") || strings.Contains(summary, "/work") {
		t.Fatal("detail in summary")
	}
	detail := formatStatus(tasks, false, 42)
	for _, want := range []string{"Workspace: /work", "Coder session: thread-123", "Reviewer session: thread-456"} {
		if !strings.Contains(detail, want) {
			t.Errorf("missing %q in %s", want, detail)
		}
	}
}

func TestHistoryGuidance(t *testing.T) {
	for _, tc := range []struct {
		reason, want string
		lab          bool
	}{
		{"termination_unconfirmed", "do not start another writer", false},
		{"uncertain", "Do not repeat", true},
		{"repair_unverified", "Do not repeat", false},
		{"permission", "bot permissions", true},
		{"session", "Never substitute", false},
		{"review_submission_limit", "retries exhausted", false},
		{"review_submission_uncertain", "Do not repeat", true},
		{"review_missing", "formal verdict", false},
		{"review_missing", "blocking discussions", true},
		{"retry_exhausted", "do not consume", false},
		{"startup_resume_session", "guarded startup retry", true},
		{"repair_limit", "limit was reached", false},
		{"unknown", "manually", false},
	} {
		e := store.HistoryEntry{ID: 2, TaskID: 1, ProjectID: 5, Issue: 42, Phase: "Blocked", Block: tc.reason, Status: "blocked", Role: "Coder", Purpose: "retry_repair", Rounds: 1, PullRequest: 7, GitLab: tc.lab}
		old := e
		old.ID, old.Reason = 1, "startup_resume_launch"
		got := formatHistory([]store.HistoryEntry{e, old})
		label := "PR #7"
		if tc.lab {
			label = "MR !7"
		}
		for _, want := range []string{"unverified", "Run 2", "Run 1", "Coder retry_repair", "reason startup_resume_launch", tc.want, label} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in %s", want, got)
			}
		}
		if strings.Count(got, "repair rounds 1") != 1 || strings.Contains(got, "--retry-") {
			t.Error(got)
		}
	}
	if !strings.Contains(nextStep("startup_launch", false, true, false), "permanent") || !strings.Contains(nextStep("", true, false, false), "control key") {
		t.Fatal("ignored controls")
	}
}

func TestHistoryRedactsPrivateDetails(t *testing.T) {
	ctx, home := t.Context(), t.TempDir()
	t.Setenv("BATONIC_HOME", home)
	t.Setenv("PATH", "")
	t.Setenv("GH_TOKEN", "secret-environment")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(ctx, home)
	check(err)
	defer func() { _ = db.Close() }()
	id, err := db.Register(ctx, store.Project{Path: t.TempDir(), Host: "github.com", Repository: "org/secret", RepositoryID: 1, OwnerID: 2, OwnerLogin: "alex", AuthorName: "Alex", AuthorEmail: "alex@example.test",
		Coder:    store.App{AppID: 3, BotID: 4, InstallationID: 5, Slug: "coder", BotLogin: "coder[bot]", KeyRef: "github.com/2/3/Coder"},
		Reviewer: store.App{AppID: 6, BotID: 7, InstallationID: 8, Slug: "reviewer", BotLogin: "reviewer[bot]", KeyRef: "github.com/2/6/Reviewer"}})
	check(err)
	task, _, err := db.Claim(ctx, id, 42)
	check(err)
	check(db.SaveTitle(ctx, id, 42, "secret-remote-title"))
	task, err = db.Begin(ctx, task, "secret-agent", filepath.Join(home, "secret-path"), strings.Repeat("a", 40), "main")
	check(err)
	task, err = db.SaveSession(ctx, task, "secret-session", map[string]string{"mode": "secret-option"})
	check(err)
	_, err = db.Finish(ctx, task, store.Outcome{Reason: "uncertain"})
	check(err)
	var out, diag bytes.Buffer
	check(Execute(ctx, []string{"status", "--issue", "42", "--history", "--limit", "1"}, "test", &out, &diag))
	if diag.Len() != 0 || strings.Contains(out.String(), "secret") || !strings.Contains(out.String(), "Coder implementation") || !strings.Contains(out.String(), "Do not repeat the write") {
		t.Fatal("missing history or leaked private details")
	}
}

func TestDependencyStatus(t *testing.T) {
	for reason, hint := range map[string]string{"awaiting merge #41": "linked change", "cycle #42 → #41 → #42": "cycle", "evidence unavailable #41": "visibility"} {
		task := store.TaskStatus{Issue: 42, Phase: "Waiting", Reason: reason}
		once := formatStatus([]store.TaskStatus{task}, false, 42)
		d := dashboard{}
		state := d.phase(task)
		if !strings.Contains(once, reason) || !strings.Contains(once, hint) || state.next != reason || state.label != "Waiting" || state.group != "waiting" {
			t.Fatal(once, state)
		}
	}
}

func TestFetchStatus(t *testing.T) {
	task := store.TaskStatus{Phase: "Blocked", Issue: 42, Role: "Coder", Reason: store.StartupFetch, Status: "blocked", Revision: strings.Repeat("a", 40), RunID: 192, Version: 3}
	if got := formatStatus([]store.TaskStatus{task}, false, 42); strings.Contains(got, "--retry-coding") || !strings.Contains(got, "exit evidence unavailable") {
		t.Fatal(got)
	}
	task.FetchCategory = "transport"
	if got := (&dashboard{}).phase(task).group; got != "attention" {
		t.Fatal(got)
	}
	task.FetchDue = 1800000000000
	if got := (&dashboard{}).phase(task).group; got != "waiting" {
		t.Fatal(got)
	}
	got := formatStatus([]store.TaskStatus{task}, false, 42)
	for _, want := range []string{"Unverified local hint", "Automatic fetch retry 1", "--retry-coding 192.3@" + task.Revision} {
		if !strings.Contains(got, want) {
			t.Fatal(got)
		}
	}
}

func TestDefaultStatusDuringTransitions(t *testing.T) {
	for _, scenario := range []string{"cancel", "disappearing checks", "confirmed absence"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			t.Setenv("BATONIC_HOME", home)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			db, err := store.Open(ctx, home)
			check(err)
			defer func() { _ = db.Close() }()
			project := offlineProject(t.TempDir())
			id, err := db.Register(ctx, project)
			check(err)
			task, _, err := db.Claim(ctx, id, 42)
			check(err)
			must := func(task store.Task, err error) store.Task { t.Helper(); check(err); return task }
			task = must(db.Begin(ctx, task, "codex", t.TempDir(), strings.Repeat("a", 40), "main"))
			task = must(db.SaveSession(ctx, task, "coder", nil))
			task = must(db.StartTurn(ctx, task))
			assertViews := func(count, label string) {
				t.Helper()
				data, err := store.ReadDashboard(ctx, home, 0)
				check(err)
				d := dashboard{}
				d.apply(update{data: data})
				frame := d.frame(120, 24)
				var out, diag bytes.Buffer
				check(Execute(ctx, []string{"status", "--once"}, "test", &out, &diag))
				if label == "" {
					if len(d.rows) != 0 || !strings.Contains(out.String(), "No unfinished") {
						t.Fatal(frame, out.String())
					}
					return
				}
				for _, view := range []string{frame, out.String()} {
					if !strings.Contains(view, count) || !strings.Contains(view, label) || label != "Ready" && strings.Contains(view, "Ready") {
						t.Errorf("want %s %s in %s", count, label, view)
					}
				}
			}
			if scenario == "cancel" {
				must(db.SetControls(ctx, task, false, true))
				must(db.FinishStopped(ctx, task, "interrupted", false))
				assertViews("1 attention", "Needs attention")
				check(db.ConfirmExit(ctx, task))
				must(db.FinishStopped(ctx, task, "interrupted", false))
				assertViews("", "")
				return
			}
			task = must(db.Finish(ctx, task, store.Outcome{PullRequest: 7, Branch: "topic", HeadSHA: strings.Repeat("b", 40)}))
			initial := "passed"
			if scenario == "confirmed absence" {
				initial = "absent"
			}
			task = must(db.ObserveCI(ctx, task, initial))
			task = must(db.Transition(ctx, task, "AwaitingMerge", "", "open"))
			observe := func(state string) {
				check(db.ObserveStatus(ctx, task, project.Reviewer.BotID, platform.Revision{HeadSHA: task.HeadSHA, Verdict: "APPROVED"}, &platform.CI{HeadSHA: task.HeadSHA, State: state}))
			}
			observe(initial)
			assertViews("1 ready", "Ready")
			if initial == "passed" {
				observe("absent")
				assertViews("1 waiting", "Verifying")
				task = must(db.ObserveCI(ctx, task, "absent"))
				if task.CIState != "empty" {
					t.Fatal(task.CIState)
				}
				assertViews("1 waiting", "Verifying")
			}
		})
	}
}

func TestRecoveryActivity(t *testing.T) {
	entry := store.HistoryEntry{ID: 42, Activity: "opaque", Status: "running", LastActivity: 123}
	for _, tc := range []struct {
		sample ipc.Activity
		want   string
	}{
		{ipc.Activity{Active: []string{"opaque"}}, "live prompt"},
		{ipc.Activity{Active: []string{"foreign"}}, "stale or unverified"},
		{ipc.Activity{Recovering: []string{"opaque"}}, "recovering"},
	} {
		got := formatHistory([]store.HistoryEntry{entry}, tc.sample)
		if !strings.Contains(got, tc.want) || !strings.Contains(got, "1970-01-01T00:02:03Z") || strings.Contains(got, "opaque") {
			t.Fatal(got)
		}
	}
	request, err := parseRecovery("resume-repair", "42.3@"+strings.Repeat("a", 40), 11)
	if err != nil || !request.ContinueRepair || request.Run != 42 || request.Version != 3 {
		t.Fatal(request, err)
	}
	if _, err = parseRecovery("resume-repair", "42@"+strings.Repeat("a", 40), 11); err == nil {
		t.Fatal("unscoped resume")
	}
}

func TestTaskDetailsShowChangeLink(t *testing.T) {
	for _, tc := range []struct {
		gitlab     bool
		host, want string
	}{
		{false, "github.com", "https://github.com/org/repo/pull/12"},
		{true, "https://gitlab.example", "https://gitlab.example/org/repo/-/merge_requests/12"},
	} {
		task := store.TaskStatus{ID: 1, Issue: 42, Repository: "org/repo", Host: tc.host, GitLab: tc.gitlab, PullRequest: 12}
		if got := formatStatus([]store.TaskStatus{task}, false, 42); !strings.Contains(got, "Change: "+tc.want) {
			t.Errorf("missing %s in %s", tc.want, got)
		}
	}
}
