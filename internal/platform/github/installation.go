package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// LookupOwner returns the numeric ID of the named personal GitHub account.
func LookupOwner(ctx context.Context, username string) (int64, error) {
	return (api{}).owner(ctx, username)
}

func (a api) owner(ctx context.Context, username string) (int64, error) {
	if !validAccount(username) {
		return 0, errors.New("invalid GitHub username")
	}
	var user actor
	if err := a.request(ctx, http.MethodGet, "/users/"+username, "", nil, &user); err != nil {
		return 0, fmt.Errorf("look up the GitHub owner: %w", err)
	}
	if user.ID <= 0 || user.Type != "User" || !strings.EqualFold(user.Login, username) {
		return 0, errors.New("expected a matching personal GitHub account")
	}
	return user.ID, nil
}

func repoName(repo string) (string, error) {
	owner, name, _ := strings.Cut(repo, "/")
	ok, _ := regexp.MatchString(`^[a-zA-Z0-9_.-]{1,100}$`, name)
	if !ok || name == "." || name == ".." || !validAccount(owner) {
		return "", errors.New("specify a GitHub repository as owner/name")
	}
	return name, nil
}

// ErrInstallationPending indicates that GitHub cannot yet find an
// installation for the repository. An organization may require approval.
var ErrInstallationPending = errors.New("select the repository for this App installation or request organization approval")

// VerifyInstallation discovers and verifies an existing installation for
// owner/name without changing the repositories authorized by the user.
func VerifyInstallation(ctx context.Context, app App, keyPEM []byte, repo string) (Binding, error) {
	return (api{}).verifyInstallation(ctx, app, keyPEM, repo)
}

func (a api) verifyInstallation(ctx context.Context, app App, keyPEM []byte, repo string) (Binding, error) {
	name, err := repoName(repo)
	if err != nil {
		return Binding{}, err
	}
	if app.Host != "github.com" || (app.Role != Coder && app.Role != Reviewer) || app.OwnerID <= 0 || app.AppID <= 0 || app.BotID <= 0 {
		return Binding{}, errors.New("invalid GitHub App registration")
	}
	key, err := parseKey(keyPEM)
	if err != nil {
		return Binding{}, err
	}
	jwt, err := signJWT(key, app.AppID, time.Now())
	if err != nil {
		return Binding{}, err
	}
	slug, err := a.verifyApp(ctx, jwt, app.OwnerID, app.AppID, app.BotID, app.Role)
	if err != nil {
		return Binding{}, err
	}
	if slug != app.Slug || !strings.EqualFold(slug+"[bot]", app.BotLogin) {
		return Binding{}, errors.New("GitHub App slug or bot login changed; verify the registration")
	}
	var install installation
	if err := a.request(ctx, http.MethodGet, "/repos/"+repo+"/installation", jwt, nil, &install); err != nil {
		if errors.Is(err, statusError(http.StatusNotFound)) {
			return Binding{}, ErrInstallationPending
		}
		return Binding{}, fmt.Errorf("look up the GitHub App installation: %w", err)
	}
	if install.ID <= 0 || install.AppID != app.AppID || install.SuspendedAt != nil || install.Selection != "selected" {
		return Binding{}, errors.New("select only authorized repositories for the active GitHub App installation")
	}
	// Resolve the numeric ID under this installation. A private repository
	// need not be visible to the unauthenticated user lookup.
	permissions := app.Role.permissions(true)
	body := map[string]any{"repositories": []string{name}, "permissions": permissions}
	var g grant
	path := fmt.Sprintf("/app/installations/%d/access_tokens", install.ID)
	if err := a.request(ctx, http.MethodPost, path, jwt, body, &g); err != nil {
		return Binding{}, fmt.Errorf("verify GitHub repository access: %w", err)
	}
	if !g.valid(permissions, time.Now()) || !strings.EqualFold(g.Repositories[0].FullName, repo) {
		return Binding{}, errors.New("GitHub installation did not grant access to the selected repository alone")
	}
	return Binding{Host: app.Host, Role: app.Role, OwnerID: app.OwnerID, AppID: app.AppID, BotID: app.BotID, InstallationID: install.ID, RepositoryID: g.Repositories[0].ID}, nil
}

// DefaultBranch verifies the registered repository ID and full name before
// returning the repository's current default branch.
func (s *TokenSource) DefaultBranch(ctx context.Context, repo string) (string, error) {
	if _, err := repoName(repo); err != nil {
		return "", err
	}
	token, err := s.PollingToken(ctx)
	if err != nil {
		return "", err
	}
	var result struct {
		ID       int64
		FullName string `json:"full_name"`
		Branch   string `json:"default_branch"`
	}
	if err := s.api.request(ctx, http.MethodGet, "/repos/"+repo, token, nil, &result); err != nil {
		return "", fmt.Errorf("read GitHub repository details: %w", err)
	}
	if result.ID != s.binding.RepositoryID || !strings.EqualFold(result.FullName, repo) || result.Branch == "" {
		return "", errors.New("verify the registered GitHub repository and its default branch")
	}
	return result.Branch, nil
}

// Protection reports direct-push and human-merge restrictions that need
// manual verification. A pull request rule alone does not exclude App bypass.
func (s *TokenSource) Protection(ctx context.Context, repo, branch string) ([]string, error) {
	if _, err := s.DefaultBranch(ctx, repo); err != nil {
		return nil, err
	}
	if branch == "" || branch == "." || branch == ".." || strings.ContainsAny(branch, "*?[]") {
		return nil, errors.New("specify a target branch")
	}
	token, err := s.PollingToken(ctx)
	if err != nil {
		return nil, err
	}
	var rules []struct{ Type string }
	path := "/repos/" + repo + "/rules/branches/" + url.PathEscape(branch) + "?per_page=100"
	err = s.api.request(ctx, http.MethodGet, path, token, nil, &rules)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	push := "No active ruleset requiring pull requests or restricting updates was found. Check direct push protections."
	if err != nil || rules == nil || len(rules) >= 100 {
		push = "Could not verify all target branch rules. Check direct push protections."
	} else {
		for _, rule := range rules {
			switch rule.Type {
			case "pull_request", "update":
				push = "A target branch rule is active. Verify that the Apps cannot bypass direct push restrictions."
			case "":
				push = "Incomplete target branch rules. Check direct push protections."
			}
		}
	}
	return []string{push, "Human-only merges are unverified. Check which actors may merge into the target branch."}, nil
}
