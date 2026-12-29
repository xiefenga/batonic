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
