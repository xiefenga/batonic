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
