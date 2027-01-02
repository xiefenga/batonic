package github

import (
	"context"
	"net/http"
	"strings"

	logincli "github.com/xiefenga/batonic/internal/credential"
	"github.com/xiefenga/batonic/internal/platform"
)

func (b Binding) authorKind() string {
	if b.Personal {
		return "User"
	}
	return "Bot"
}

// Personal verifies the active github.com user and repository push permission.
func Personal(ctx context.Context, repo string) (Binding, string, error) {
	token, err := logincli.LoginToken(ctx, "gh", "github.com")
	if err != nil {
		return Binding{}, "", err
	}
	return (api{}).personal(ctx, repo, token)
}

func (a api) personal(ctx context.Context, repo, token string) (Binding, string, error) {
	var u struct {
		ID          int64
		Login, Type string
	}
	var r struct {
		ID          int64
		FullName    string `json:"full_name"`
		Branch      string `json:"default_branch"`
		Archived    bool
		Permissions struct{ Push bool }
	}
	if _, err := repoName(repo); err != nil {
		return Binding{}, "", err
	}
	if err := a.request(ctx, http.MethodGet, "/user", token, nil, &u); err != nil {
		return Binding{}, "", err
	}
	if u.ID <= 0 || u.Type != "User" || !validAccount(u.Login) || strings.Contains(u.Login, token) {
		return Binding{}, "", platform.ErrCredential
	}
	if err := a.request(ctx, http.MethodGet, "/repos/"+repo, token, nil, &r); err != nil {
		return Binding{}, "", err
	}
	if !strings.EqualFold(r.FullName, repo) || r.ID <= 0 || r.Archived || !r.Permissions.Push || r.Branch == "" {
		return Binding{}, "", platform.ErrPermission
	}
	return Binding{Host: "github.com", Role: Coder, Personal: true, OwnerID: u.ID, BotID: u.ID, RepositoryID: r.ID}, u.Login, nil
}

// PersonalSource rechecks the CLI account before each credential release.
func PersonalSource(b Binding, repo, login string) *TokenSource {
	return &TokenSource{binding: b, personalRepo: repo, personalLogin: login}
}

func (s *TokenSource) personalToken(ctx context.Context) (string, error) {
	token, err := logincli.LoginToken(ctx, "gh", "github.com")
	if err != nil {
		return "", platform.ErrCredential
	}
	b, login, err := s.api.personal(ctx, s.personalRepo, token)
	if err != nil {
		return "", err
	}
	if b != s.binding || login != s.personalLogin {
		return "", platform.ErrCredential
	}
	return token, nil
}
