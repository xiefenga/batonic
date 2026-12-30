package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
			PullRequest: 7, CIState: "failed", RepairRounds: 1, Reason: "permission",
			RunID: 10, Role: "Reviewer", Agent: "codex", Status: "blocked", StartedAt: 1,
			Workspace: "/work", CoderSession: "thread-123", ReviewerSession: "thread-456"},
		{Host: "gitlab.com", Repository: "group/project", Issue: 42, GitLab: true, PullRequest: 8, Phase: "Reviewing"},
	}
	summary := formatStatus(tasks, false, 0)
	for _, want := range []string{"Local snapshot", "github.com/org/repo#42", "Blocked", "PR #7", "CI failed", "repairs 1", "reason permission", "Run 10  Reviewer  codex  blocked  started 1970-01-01T00:00:01Z", "MR !8", "No runs recorded"} {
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
		{"review_stalled", "--resume-review", false},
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
