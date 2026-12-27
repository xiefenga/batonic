package prompt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCoding(t *testing.T) {
	home := t.TempDir()
	write := func(root, body string) {
		dir := filepath.Join(root, "prompts")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "coding.md"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, "projects", "1"), "local override")
	load := func() (Coding, error) { return Load(home, "org/repo", 42, "release/1") }
	p, err := load()
	if err != nil || !strings.Contains(p.Initial, "Closes #42") || !strings.Contains(p.Initial, "release/1") || !strings.HasSuffix(p.Continue, p.Initial) || p.Initial == p.Continue {
		t.Fatal(p, err)
	}
	write(home, "{{if .Continuation}}again {{end}}{{.Repository}} {{.Issue}} {{.Target}}")
	p, err = load()
	if err != nil || p.Initial != "org/repo 42 release/1" || p.Continue != "again "+p.Initial {
		t.Fatal(p, err)
	}
	for _, invalid := range []string{"{{", "{{.Secret}}", "{{if not .Continuation}}first{{end}}", " "} {
		write(home, invalid)
		if _, err = load(); err == nil {
			t.Fatal("accepted invalid override")
		}
	}
}

func TestRevisionPrompts(t *testing.T) {
	home := t.TempDir()
	r := Revision{Repository: "org/project", Issue: 1, PullRequest: 2, Target: "main", Branch: "feature", HeadSHA: "abcdef", Round: 2, CIFailed: true}
	review, err := Review(home, r)
	if err != nil || !strings.Contains(review.Initial, "commit_id abcdef") || review.Initial == review.Continue {
		t.Fatal(review, err)
	}
	repair, err := Repair(home, r)
	if err != nil || !strings.Contains(repair.Initial, "failed checks") || !strings.Contains(repair.Initial, "round 2") || repair.Initial == repair.Continue {
		t.Fatal(repair, err)
	}
	coding, err := Load(home, r.Repository, r.Issue, r.Target)
	if err != nil {
		t.Fatal(err)
	}
	for _, messages := range []Coding{coding, review, repair} {
		for _, text := range []string{messages.Initial, messages.Continue} {
			for _, required := range []string{`"$BATONIC_TOOLS/git"`, `"$BATONIC_TOOLS/gh"`, "{ viewer { login } }", "BATONIC_BOT_LOGIN", "Before writing"} {
				if !strings.Contains(text, required) {
					t.Errorf("missing managed identity instruction %q", required)
				}
			}
		}
	}
	if err := os.Mkdir(filepath.Join(home, "prompts"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "prompts", "review.md"), []byte("review {{.PullRequest}} {{.HeadSHA}}"), 0600); err != nil {
		t.Fatal(err)
	}
	v, err := Review(home, r)
	if err != nil || v.Initial != "review 2 abcdef" {
		t.Fatal(v, err)
	}
	if other, err := Repair(home, r); err != nil || other != repair {
		t.Fatal("review override changed repair")
	}
}
