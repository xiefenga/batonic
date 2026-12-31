package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/daemon"
	"github.com/xiefenga/batonic/internal/store"
)

func TestPollArguments(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, args := range [][]string{
		{"path", "--retry-review", "1.3@" + sha},
		{"path", "--issue", "42", "--retry-coding", "1@" + sha},
		{"path", "--issue", "42", "--retry-review", "1.0@" + sha},
		{"path", "--issue", "42", "--retry-review", "1.3@" + sha, "--resume-review", "1@" + sha},
		{}, {"path", "--issue", "0"}, {"path", "--issue", "-1"}, {"path", "--bad"}, {"path", "other"},
		{"path", "--resume-review", "1@" + sha},
		{"path", "--resume-coding", "1@" + sha},
		{"path", "--issue", "42", "--resume-review", "1@bad"},
		{"path", "--issue", "42", "--resume-coding", "0@" + sha},
		{"path", "--issue", "42", "--resume-coding", "1@" + strings.Repeat("g", 40)},
		{"path", "--issue", "42", "--resume-review", "1@" + sha, "--resume-coding", "1@" + sha},
	} {
		var out, diag bytes.Buffer
		if Execute(t.Context(), append([]string{"project", "poll"}, args...), "test", &out, &diag) == nil || diag.Len() == 0 || out.Len() != 0 {
			t.Fatal(args)
		}
	}
	var out, diag bytes.Buffer
	if err := Execute(t.Context(), []string{"project", "poll", "--help"}, "test", &out, &diag); err != nil || !strings.Contains(out.String(), "--issue") {
		t.Fatal(err)
	}
}

func TestTaskDetail(t *testing.T) {
	if got := taskDetail(daemon.Result{PullRequest: 7}, true); got != "MR !7" {
		t.Fatal(got)
	}
	s := taskDetail(daemon.Result{Phase: "Blocked", PullRequest: 7, IssueState: "OPEN", OpenThreads: 1, Rounds: 2, Cleanup: "trees retained", Reason: "closed_unmerged"}, false)
	for _, v := range []string{"PR #7", "issue=OPEN", "open_threads=1", "repairs=2", "trees retained", "closed_unmerged", "Needs input", "Verify the issue"} {
		if !strings.Contains(s, v) {
			t.Fatalf("missing %s in %s", v, s)
		}
	}
}

func TestStartupArguments(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, role := range []string{"Coder", "Reviewer"} {
		task := store.TaskStatus{Role: role, Issue: 42, RunID: 7, Version: 12, Revision: sha, Reason: store.StartupSession, Status: "blocked", Phase: "Blocked"}
		out := formatStatus([]store.TaskStatus{task}, false, 42)
		flag := "retry-review"
		if role == "Coder" {
			flag = "retry-coding"
		}
		if !strings.Contains(out, "--issue 42 --"+flag+" 7.12@"+sha) {
			t.Fatal(out)
		}
		got, err := parseRecovery(flag, "7.12@"+sha, 42)
		if err != nil || got != (daemon.Resume{Run: 7, Version: 12, SHA: sha, Coding: role == "Coder"}) {
			t.Fatal(got, err)
		}
	}
}

func TestRepairRetryArguments(t *testing.T) {
	sha := strings.Repeat("b", 40)
	task := store.TaskStatus{Role: "Coder", PullRequest: 7, Issue: 42, RunID: 9, Version: 13, Revision: sha, Reason: "session", Status: "blocked", Phase: "Blocked"}
	if strings.Contains(formatStatus([]store.TaskStatus{task}, false, 42), "--retry-") {
		t.Fatal("missing exit proof")
	}
	task.RetryRepair = true
	out := formatStatus([]store.TaskStatus{task}, false, 42)
	if !strings.Contains(out, "--issue 42 --retry-repair 9.13@"+sha) {
		t.Fatal(out)
	}
	got, err := parseRecovery("retry-repair", "9.13@"+sha, 42)
	if err != nil || got != (daemon.Resume{Run: 9, Version: 13, SHA: sha, Repair: true}) {
		t.Fatal(got, err)
	}
}

func TestResumeSessionArguments(t *testing.T) {
	sha := strings.Repeat("a", 40)
	task := store.TaskStatus{Issue: 42, Phase: "Blocked", Role: "Coder", Status: "blocked", RunID: 4, Version: 8, Revision: sha, Reason: "interrupted", ResumeSession: true}
	if out := formatStatus([]store.TaskStatus{task}, false, 42); !strings.Contains(out, "--issue 42 --resume-session 4.8@"+sha) || strings.Contains(out, "--retry-") {
		t.Fatal(out)
	}
	got, err := parseRecovery("resume-session", "4.8@"+sha, 42)
	if err != nil || got != (daemon.Resume{Run: 4, Version: 8, SHA: sha, Session: true}) {
		t.Fatal(got, err)
	}
	if _, err := parseRecovery("resume-session", "4@"+sha, 42); err == nil {
		t.Fatal("missing version")
	}
}

func TestReauthorizeArguments(t *testing.T) {
	sha := strings.Repeat("a", 40)
	task := store.TaskStatus{Issue: 42, Phase: "Blocked", Role: "Coder", Status: "blocked", RunID: 4, Version: 8, Revision: sha, Reason: "authorization", Reauthorize: true}
	if out := formatStatus([]store.TaskStatus{task}, false, 42); !strings.Contains(out, "--issue 42 --reauthorize 4.8@"+sha) {
		t.Fatal(out)
	}
	got, err := parseRecovery("reauthorize", "4.8@"+sha, 42)
	if err != nil || got != (daemon.Resume{Run: 4, Version: 8, SHA: sha, Reauthorize: true}) {
		t.Fatal(got, err)
	}
	if _, err = parseRecovery("reauthorize", "4@"+sha, 42); err == nil {
		t.Fatal("missing version")
	}
}

func TestPublicationArguments(t *testing.T) {
	sha := strings.Repeat("a", 40)
	r, err := parseRecovery("resume-coding", "4.8@"+sha+":fix/topic", 42)
	if err != nil || r != (daemon.Resume{Run: 4, Version: 8, Coding: true, SHA: sha, Branch: "fix/topic"}) {
		t.Fatal(r, err)
	}
	if _, err := parseRecovery("resume-coding", "4.8@"+sha, 42); err == nil {
		t.Fatal("missing branch")
	}
}
