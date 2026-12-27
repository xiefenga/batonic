// Package prompt renders trusted user-wide or embedded instructions.
package prompt

import (
	"bytes"
	_ "embed"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/template"
)

//go:embed templates/coding.md
var coding string

// Coding is an immutable pair of prompts for a single run.
type Coding struct{ Initial, Continue string }

// Load renders a snapshot before dispatch. Only verified identifiers enter
// templates. The agent reads the issue directly through its scoped gh command.
func Load(home, repo string, issue int64, target string) (Coding, error) {
	if !filepath.IsAbs(home) || issue <= 0 || repo == "" || target == "" || strings.ContainsAny(repo+target, "\r\n\x00") {
		return Coding{}, errors.New("invalid coding prompt inputs")
	}
	source := coding
	path := filepath.Join(home, "prompts", "coding.md")
	if _, err := os.Lstat(path); err == nil {
		data, err := os.ReadFile(path)
		if err != nil {
			return Coding{}, errors.New("cannot read global prompts/coding.md")
		}
		source = string(data)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Coding{}, errors.New("cannot inspect global prompts/coding.md")
	}
	tmpl, err := template.New("coding").Option("missingkey=error").Parse(source)
	if err != nil {
		return Coding{}, errors.New("invalid template in prompts/coding.md")
	}
	var pair Coding
	for _, dest := range []*string{&pair.Initial, &pair.Continue} {
		var b bytes.Buffer
		data := struct {
			Repository   string
			Issue        int64
			Target       string
			Continuation bool
		}{repo, issue, target, dest == &pair.Continue}
		if err := tmpl.Execute(&b, data); err != nil || strings.TrimSpace(b.String()) == "" {
			return Coding{}, errors.New("check fields and content in prompts/coding.md")
		}
		*dest = b.String()
	}
	return pair, nil
}
