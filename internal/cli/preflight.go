package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/xiefenga/batonic/internal/config"
)

type checkout struct {
	path, repository, name, email string
}

func inspectCheckout(ctx context.Context, path string) (checkout, error) {
	return inspectRemote(ctx, path, githubRepo, "GitHub")
}

func inspectRemote(ctx context.Context, path string, parse func(string) string, provider string) (checkout, error) {
	root, git, err := checkoutRoot(ctx, path)
	if err != nil {
		return checkout{}, err
	}
	remote := git("remote")
	if remote == "" || strings.HasPrefix(remote, "-") {
		return checkout{}, registrationFailure("Configure exactly one " + provider + " remote.")
	}
	fetch := parse(git("remote", "get-url", "--all", remote))
	push := parse(git("remote", "get-url", "--push", "--all", remote))
	if provider == "GitLab" && (fetch == "" || fetch != push) {
		return checkout{}, registrationFailure("Use matching credential-free GitLab fetch and push URLs with the specified scheme, host and port.")
	}
	if fetch == "" || !strings.EqualFold(fetch, push) {
		return checkout{}, registrationFailure("Use one matching GitHub.com fetch and push repository over HTTPS or SSH, without credentials.")
	}
	ident := git("-c", "user.useConfigOnly=true", "var", "GIT_AUTHOR_IDENT")
	fields := regexp.MustCompile(`^([^<>]+) <([^<>[:space:]]+@[^<>[:space:]]+)> [0-9]+ [+-][0-9]{4}$`).FindStringSubmatch(ident)
	if fields == nil || strings.TrimSpace(fields[1]) == "" {
		return checkout{}, registrationFailure("Configure the owner's Git user.name and user.email for this checkout.")
	}
	return checkout{path: filepath.Clean(root), repository: fetch, name: fields[1], email: fields[2]}, nil
}

func githubRepo(remote string) string {
	parts := regexp.MustCompile(`(?i)^(?:https://github\.com/|ssh://git@github\.com/|git@github\.com:)([a-z0-9][a-z0-9-]{0,38})/([a-z0-9_.-]+)/?$`).FindStringSubmatch(remote)
	if parts == nil || strings.Contains(parts[1], "--") || strings.HasSuffix(parts[1], "-") {
		return ""
	}
	name := strings.TrimSuffix(parts[2], ".git")
	if name == "" || len(name) > 100 || name == "." || name == ".." {
		return ""
	}
	return parts[1] + "/" + name
}

func checkTools(s config.Settings, lookup func(string) (string, error)) error {
	if _, err := lookup("gh"); err != nil {
		return registrationFailure("Install the GitHub CLI (gh) and add it to PATH.")
	}
	if _, err := lookup(s.Agents[s.Coding.Agent].Command); err != nil {
		return registrationFailure("Install the configured coding agent or check its command in config.yaml.")
	}
	if _, err := lookup(s.Agents[s.Review.Agent].Command); err != nil {
		return registrationFailure("Install the configured review agent or check its command in config.yaml.")
	}
	return nil
}

func checkoutRoot(ctx context.Context, path string) (string, func(...string) string, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", nil, registrationFailure("Install Git and add it to PATH.")
	}
	if path == "" {
		return "", nil, registrationFailure("Specify a trusted Git checkout.")
	}
	// Ignore process-level repository, index, author and config overrides.
	// Read the user's effective settings in the checkout without changing it.
	var env []string
	for _, item := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(item), "GIT_") {
			env = append(env, item)
		}
	}
	git := func(args ...string) string {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = path
		cmd.Env = env
		raw, err := cmd.Output()
		if err != nil {
			return ""
		}
		line := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
		if strings.ContainsAny(line, "\n\r\x00") {
			return ""
		}
		return line
	}
	root := git("rev-parse", "--show-toplevel")
	if !filepath.IsAbs(root) {
		return "", nil, registrationFailure("Specify a trusted Git working tree.")
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", nil, registrationFailure("Check access to the Git working tree.")
	}
	return root, git, nil
}
