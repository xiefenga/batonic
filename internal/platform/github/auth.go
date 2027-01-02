package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Role identifies an independent GitHub App.
type Role string

const (
	// Coder can push changes and open pull requests.
	Coder Role = "Coder"
	// Reviewer reviews pull requests with read-only code access.
	Reviewer Role = "Reviewer"
)

// Binding identifies a single App installation and managed repository.
// OwnerID identifies the developer who owns the App, not the organization
// or personal account that installed it.
type Binding struct {
	Personal                                            bool
	Host                                                string
	Role                                                Role
	OwnerID, AppID, BotID, InstallationID, RepositoryID int64
}

func (r Role) permissions(polling bool) map[string]string {
	if r == mergerRole {
		return map[string]string{"metadata": "read", "contents": "write", "pull_requests": "read"}
	}
	p := map[string]string{"metadata": "read", "contents": "read", "issues": "read", "pull_requests": "read", "checks": "read", "statuses": "read", "actions": "read"}
	if !polling {
		p["pull_requests"] = "write"
		if r == Coder {
			p["contents"] = "write"
		}
	}
	return p
}

// TokenSource holds an immutable project binding and separate in-memory
// credentials for the agent and the read-only poller.
type TokenSource struct {
	personalRepo, personalLogin string
	LocalReview                 bool
	api                         api
	now                         func() time.Time
	binding                     Binding
	key                         *rsa.PrivateKey
	gate                        chan struct{}
	agent, poller               credential
}

// String prevents accidental disclosure of cached tokens in diagnostics.
func (s *TokenSource) String() string { return "GitHub installation credentials (redacted)" }

// GoString redacts credentials in Go-syntax formatting too.
func (s *TokenSource) GoString() string { return s.String() }

type credential struct {
	token   string
	expires time.Time
}

// NewTokenSource binds a GitHub.com App's PEM key to an existing registration.
func NewTokenSource(binding Binding, keyPEM []byte) (*TokenSource, error) {
	if binding.Personal || binding.Host != "github.com" || (binding.Role != Coder && binding.Role != Reviewer) ||
		binding.OwnerID <= 0 || binding.AppID <= 0 || binding.BotID <= 0 || binding.InstallationID <= 0 || binding.RepositoryID <= 0 {
		return nil, errors.New("invalid GitHub App binding")
	}
	key, err := parseKey(keyPEM)
	if err != nil {
		return nil, err
	}
	return &TokenSource{binding: binding, key: key, now: time.Now, gate: make(chan struct{}, 1)}, nil
}

func parseKey(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block != nil {
		switch block.Type {
		case "RSA PRIVATE KEY":
			if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
				return key, nil
			}
		case "PRIVATE KEY":
			if raw, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
				if key, ok := raw.(*rsa.PrivateKey); ok {
					return key, nil
				}
			}
		}
	}
	return nil, errors.New("expected a GitHub App RSA private key in PEM format")
}

func signJWT(key *rsa.PrivateKey, appID int64, now time.Time) (string, error) {
	encode := base64.RawURLEncoding.EncodeToString
	claims := fmt.Sprintf(`{"iat":%d,"exp":%d,"iss":"%d"}`, now.Add(-time.Minute).Unix(), now.Add(9*time.Minute).Unix(), appID)
	data := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode([]byte(claims))
	sum := sha256.Sum256([]byte(data))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("cannot sign GitHub App JWT")
	}
	return data + "." + encode(sig), nil
}

// Token returns the registered personal login token or a role-scoped App token. Pass the run context
// on each use so cancelled runs cannot obtain or renew credentials.
func (s *TokenSource) Token(ctx context.Context) (string, error) {
	return s.get(ctx, false)
}

// PollingToken limits App credentials to read access. A personal login retains
// its write permissions, so callers must also guard read requests.
func (s *TokenSource) PollingToken(ctx context.Context) (string, error) {
	return s.get(ctx, true)
}

const renewalWindow = time.Minute

func (s *TokenSource) get(ctx context.Context, polling bool) (string, error) {
	if s.binding.Personal {
		return s.personalToken(ctx)
	}
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	cached := &s.agent
	if polling {
		cached = &s.poller
	}
	if !cached.expires.After(s.now().Add(renewalWindow)) {
		next, err := s.issue(ctx, polling)
		if err != nil {
			return "", err
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		*cached = next
	}
	return cached.token, nil
}

type appInfo struct {
	ID          int64
	Slug        string
	Owner       struct{ ID int64 }
	Permissions map[string]string
}

// LookupApp identifies an existing developer-owned App from its stored key.
func LookupApp(ctx context.Context, ownerID, appID int64, role Role, keyPEM []byte) (App, error) {
	if ownerID <= 0 || appID <= 0 || (role != Coder && role != Reviewer && role != mergerRole) {
		return App{}, errors.New("invalid GitHub App identity")
	}
	key, err := parseKey(keyPEM)
	if err != nil {
		return App{}, err
	}
	jwt, err := signJWT(key, appID, time.Now())
	if err != nil {
		return App{}, err
	}
	return (api{}).lookupApp(ctx, jwt, ownerID, appID, role)
}

func (a api) verifyApp(ctx context.Context, jwt string, ownerID, appID, botID int64, role Role) (string, error) {
	app, err := a.lookupApp(ctx, jwt, ownerID, appID, role)
	if err != nil {
		return "", err
	}
	if app.BotID != botID {
		return "", errors.New("GitHub App bot identity changed")
	}
	return app.Slug, nil
}

func (a api) lookupApp(ctx context.Context, jwt string, ownerID, appID int64, role Role) (App, error) {
	var app appInfo
	if err := a.request(ctx, http.MethodGet, "/app", jwt, nil, &app); err != nil {
		return App{}, fmt.Errorf("verify GitHub App: %w", err)
	}
	if app.ID != appID || app.Owner.ID != ownerID || app.Slug == "" || !maps.Equal(app.Permissions, role.permissions(false)) {
		return App{}, errors.New("GitHub App identity or permissions changed; check the registered role")
	}
	bot, err := a.bot(ctx, app.Slug)
	if err != nil {
		return App{}, err
	}
	return App{Host: "github.com", OwnerID: ownerID, AppID: app.ID, BotID: bot.ID, Slug: app.Slug, BotLogin: bot.Login, Role: role}, nil
}

type actor struct {
	ID          int64
	Login, Type string
}

func (a api) bot(ctx context.Context, slug string) (actor, error) {
	login := slug + "[bot]"
	var user actor
	if err := a.request(ctx, http.MethodGet, "/users/"+url.PathEscape(login), "", nil, &user); err != nil {
		return actor{}, fmt.Errorf("verify GitHub bot: %w", err)
	}
	if user.ID <= 0 || user.Type != "Bot" || !strings.EqualFold(user.Login, login) {
		return actor{}, errors.New("invalid GitHub App bot")
	}
	return user, nil
}

type installation struct {
	Permissions map[string]string
	ID          int64
	AppID       int64      `json:"app_id"`
	SuspendedAt *time.Time `json:"suspended_at"`
	Selection   string     `json:"repository_selection"`
}

type grant struct {
	Token        string
	Expires      time.Time `json:"expires_at"`
	Permissions  map[string]string
	Repositories []struct {
		ID       int64
		FullName string `json:"full_name"`
	}
}

// VerifyCoder rechecks the App, bot, permissions and installation without
// relying on a cached polling token or minting a write token.
func (s *TokenSource) VerifyCoder(ctx context.Context) error {
	if s.binding.Role != Coder {
		return errors.New("expected GitHub Coder")
	}
	if s.binding.Personal {
		_, err := s.personalToken(ctx)
		return err
	}
	_, err := s.installationJWT(ctx, Coder.permissions(false))
	return err
}

func (s *TokenSource) installationJWT(ctx context.Context, required map[string]string) (string, error) {
	b := s.binding
	jwt, err := signJWT(s.key, b.AppID, s.now())
	if err != nil {
		return "", err
	}
	if _, err := s.api.verifyApp(ctx, jwt, b.OwnerID, b.AppID, b.BotID, b.Role); err != nil {
		return "", err
	}
	path := fmt.Sprintf("/app/installations/%d", b.InstallationID)
	var install installation
	if err := s.api.request(ctx, http.MethodGet, path, jwt, nil, &install); err != nil {
		return "", fmt.Errorf("verify GitHub installation: %w", err)
	}
	if install.ID != b.InstallationID || install.AppID != b.AppID || install.SuspendedAt != nil || install.Selection != "selected" {
		return "", errors.New("verify the active GitHub App installation and select only authorized repositories")
	}
	if required != nil && !maps.Equal(install.Permissions, required) {
		return "", errors.New("verify GitHub installation permissions for the registered Coder")
	}
	return jwt, nil
}

func (s *TokenSource) issue(ctx context.Context, polling bool) (credential, error) {
	b := s.binding
	jwt, err := s.installationJWT(ctx, nil)
	if err != nil {
		return credential{}, err
	}
	path := fmt.Sprintf("/app/installations/%d", b.InstallationID)
	permissions := b.Role.permissions(polling)
	body := map[string]any{"repository_ids": []int64{b.RepositoryID}, "permissions": permissions}
	var g grant
	if err := s.api.request(ctx, http.MethodPost, path+"/access_tokens", jwt, body, &g); err != nil {
		return credential{}, fmt.Errorf("request GitHub installation token: %w", err)
	}
	if !g.valid(permissions, s.now()) || g.Repositories[0].ID != b.RepositoryID {
		return credential{}, errors.New("invalid GitHub installation token scope or expiry")
	}
	return credential{token: g.Token, expires: g.Expires}, nil
}

func (g grant) valid(want map[string]string, now time.Time) bool {
	return g.Token != "" && !strings.ContainsAny(g.Token, " \r\n\t\x00") &&
		g.Expires.After(now.Add(renewalWindow)) && !g.Expires.After(now.Add(time.Hour+time.Minute)) &&
		maps.Equal(g.Permissions, want) &&
		len(g.Repositories) == 1 && g.Repositories[0].ID > 0
}
