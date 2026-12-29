// Package prompt renders trusted user-wide or embedded instructions.
package prompt

import (
	"bytes"
	"crypto/sha256"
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

//go:embed templates/review.md
var review string

//go:embed templates/repair.md
var repair string

//go:embed templates/gitlab.md
var lab string

// GitLab renders a role-specific prompt for the numeric project API.
func GitLab(home, purpose string, r Revision) (Coding, error) {
	if r.ProjectID <= 0 || purpose != "coding" && purpose != "review" && purpose != "repair" {
		return Coding{}, errors.New("invalid GitLab prompt")
	}
	r.Purpose = purpose
	if purpose == "coding" {
		return render(home, "gitlab-"+purpose, lab, r)
	}
	return followup(home, "gitlab-"+purpose, lab, r)
}

// Revision identifies the verified PR and revision for review or repair.
type Revision struct {
	ProjectID                           int64
	Purpose                             string
	Repository, Target, Branch, HeadSHA string
	Issue, PullRequest                  int64
	Round                               int
	CIFailed                            bool
}

// Review renders a review or re-review of a single exact commit.
func Review(home string, r Revision) (Coding, error) { return followup(home, "review", review, r) }

// Repair renders the instructions for one combined repair.
func Repair(home string, r Revision) (Coding, error) { return followup(home, "repair", repair, r) }

func followup(home, name, source string, r Revision) (Coding, error) {
	if r.PullRequest <= 0 || r.HeadSHA == "" || r.Branch == "" || strings.ContainsAny(r.HeadSHA+r.Branch, "\r\n\x00") {
		return Coding{}, errors.New("invalid pull request inputs")
	}
	return render(home, name, source, r)
}

// Coding is an immutable pair of prompts for a single run.
type Coding struct {
	Initial, Continue string
	Version           [32]byte
}

// Versions validates both renderings and identifies the exact template sources
// for one platform, independent of issue data or local project files.
func Versions(home string, gitlab bool) (map[string][32]byte, error) {
	r := Revision{Repository: "org/repo", ProjectID: 1, Issue: 1, PullRequest: 2, Target: "main", Branch: "topic", HeadSHA: strings.Repeat("a", 40), Round: 1}
	versions := make(map[string][32]byte)
	for _, name := range []string{"coding", "review", "repair"} {
		var pair Coding
		var err error
		switch {
		case gitlab:
			pair, err = GitLab(home, name, r)
		case name == "coding":
			pair, err = Load(home, r.Repository, r.Issue, r.Target)
		case name == "review":
			pair, err = Review(home, r)
		default:
			pair, err = Repair(home, r)
		}
		if err != nil {
			return nil, err
		}
		versions[name] = pair.Version
	}
	return versions, nil
}

// Load renders a snapshot before dispatch. Only verified identifiers enter
// templates. The agent reads the issue directly through its scoped gh command.
func Load(home, repo string, issue int64, target string) (Coding, error) {
	return render(home, "coding", coding, Revision{Repository: repo, Issue: issue, Target: target})
}

func render(home, name, source string, r Revision) (Coding, error) {
	repo, issue, target := r.Repository, r.Issue, r.Target
	if !filepath.IsAbs(home) || issue <= 0 || repo == "" || target == "" || strings.ContainsAny(repo+target, "\r\n\x00") {
		return Coding{}, errors.New("invalid coding prompt inputs")
	}
	filename := name + ".md"
	path := filepath.Join(home, "prompts", filename)
	if _, err := os.Lstat(path); err == nil {
		data, err := os.ReadFile(path)
		if err != nil {
			return Coding{}, errors.New("cannot read global prompts/" + filename)
		}
		source = string(data)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Coding{}, errors.New("cannot inspect global prompts/" + filename)
	}
	tmpl, err := template.New(name).Option("missingkey=error").Parse(source)
	if err != nil {
		return Coding{}, errors.New("invalid template in prompts/" + filename)
	}
	pair := Coding{Version: sha256.Sum256([]byte(source))}
	for _, dest := range []*string{&pair.Initial, &pair.Continue} {
		var b bytes.Buffer
		data := struct {
			Revision
			Continuation bool
		}{r, dest == &pair.Continue}
		if err := tmpl.Execute(&b, data); err != nil || strings.TrimSpace(b.String()) == "" {
			return Coding{}, errors.New("check fields and content in prompts/" + filename)
		}
		*dest = b.String()
	}
	return pair, nil
}
