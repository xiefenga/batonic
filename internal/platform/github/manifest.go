package github

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// Registration specifies one developer-owned App. Set Public explicitly
// only when the App must be installable outside its owner's account.
type Registration struct {
	Username string
	OwnerID  int64
	Role     Role
	// Suffix disambiguates a name already taken on GitHub.
	Suffix string
	Public bool
}

// App identifies a registered App independently of where it is installed.
// Store the corresponding private key in the system credential store.
type App struct {
	Host                  string
	OwnerID, AppID, BotID int64
	Slug, BotLogin        string
	Role                  Role
}

// InstallURL is the GitHub page where the owner selects repositories.
func (app App) InstallURL() string {
	return "https://github.com/apps/" + url.PathEscape(app.Slug) + "/installations/new"
}

func (r Registration) name() (string, error) {
	if !validAccount(r.Username) || r.OwnerID <= 0 || (r.Role != Coder && r.Role != Reviewer) {
		return "", errors.New("specify a GitHub username, numeric owner ID and App role")
	}
	end := " Batonic " + string(r.Role)
	if r.Suffix != "" {
		if ok, _ := regexp.MatchString(`^[a-zA-Z0-9]{1,8}$`, r.Suffix); !ok {
			return "", errors.New("use at most eight letters or digits for the GitHub App name suffix")
		}
		end += " " + r.Suffix
	}
	const maxLength = 34
	return r.Username[:min(len(r.Username), maxLength-len(end))] + end, nil
}

func validAccount(name string) bool {
	ok, _ := regexp.MatchString(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,38}$`, name)
	return ok && !strings.HasSuffix(name, "-") && !strings.Contains(name, "--")
}

// RegisterApp serves a single-use GitHub manifest form on loopback. Show
// should display or open the URL and return immediately. Save must store
// the key before returning. No private key is returned to the browser.
func RegisterApp(ctx context.Context, opts Registration, show func(string) error, save func(context.Context, App, []byte) error) (App, error) {
	return (api{}).register(ctx, opts, show, save)
}

func (a api) register(ctx context.Context, opts Registration, show func(string) error, save func(context.Context, App, []byte) error) (App, error) {
	name, err := opts.name()
	if err != nil {
		return App{}, err
	}
	if show == nil || save == nil {
		return App{}, errors.New("GitHub App registration needs a browser link and credential storage")
	}
	code, err := manifestCode(ctx, opts, name, show)
	if err != nil {
		return App{}, err
	}
	var result struct {
		appInfo
		Name, PEM string
	}
	if err := a.request(ctx, http.MethodPost, "/app-manifests/"+url.PathEscape(code)+"/conversions", "", nil, &result); err != nil {
		return App{}, fmt.Errorf("exchange the GitHub App registration code: %w", err)
	}
	if result.ID <= 0 || result.Owner.ID != opts.OwnerID || result.Name != name || result.Slug == "" || !maps.Equal(result.Permissions, opts.Role.permissions(false)) {
		return App{}, errors.New("GitHub App owner, name or permissions did not match the registration")
	}
	key := []byte(result.PEM)
	defer clear(key)
	if _, err := parseKey(key); err != nil {
		return App{}, err
	}
	bot, err := a.bot(ctx, result.Slug)
	if err != nil {
		return App{}, err
	}
	app := App{Host: "github.com", OwnerID: opts.OwnerID, AppID: result.ID, BotID: bot.ID, Slug: result.Slug, BotLogin: bot.Login, Role: opts.Role}
	if err := save(ctx, app, key); err != nil {
		return App{}, errors.New("could not store the GitHub App key; check the system credential store and rotate the key")
	}
	return app, nil
}

const registrationPage = `<!doctype html>
<meta charset="utf-8">
<title>Register a Batonic GitHub App</title>
<h1>Register {{.Name}}</h1>
<p>Keep the suggested name. If it is taken, restart registration with a short suffix.</p>
<p>After registration choose “Only select repositories” and select the intended repository.</p>
<form action="https://github.com/settings/apps/new?state={{.State}}" method="post">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<button type="submit">Continue on GitHub</button>
</form>`

func manifestCode(ctx context.Context, opts Registration, name string, show func(string) error) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return "", errors.New("could not listen on loopback for GitHub registration")
	}
	host := ln.Addr().String()
	formPath := "/" + rand.Text()
	state := rand.Text()
	raw, err := json.Marshal(map[string]any{
		"name":                name,
		"url":                 "https://github.com/xiefenga/batonic",
		"redirect_url":        "http://" + host + "/callback",
		"public":              opts.Public,
		"default_permissions": opts.Role.permissions(false),
	})
	if err != nil {
		_ = ln.Close()
		return "", errors.New("could not encode GitHub App manifest")
	}
	page := template.Must(template.New("registration").Parse(registrationPage))
	codes := make(chan string, 1)
	var used atomic.Bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; form-action https://github.com; frame-ancestors 'none'")
		if r.Host != host || r.Method != http.MethodGet || ctx.Err() != nil {
			http.Error(w, "Invalid registration request.", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case formPath:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_ = page.Execute(w, struct{ Name, State, Manifest string }{name, state, string(raw)})
		case "/callback":
			q, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil || len(q["state"]) != 1 || q.Get("state") != state || len(q["code"]) != 1 || q.Get("code") == "" {
				http.Error(w, "Invalid registration callback.", http.StatusBadRequest)
				return
			}
			if !used.CompareAndSwap(false, true) {
				http.Error(w, "Registration callback already received.", http.StatusGone)
				return
			}
			_, _ = io.WriteString(w, "Registration callback received. Return to Batonic to complete setup.")
			codes <- q.Get("code")
		default:
			http.NotFound(w, r)
		}
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10, ErrorLog: log.New(io.Discard, "", 0)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(ln)
	}()
	defer func() {
		timeout, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		if err := server.Shutdown(timeout); err != nil {
			_ = server.Close()
		}
		<-done
	}()
	if err := show("http://" + host + formPath); err != nil {
		return "", errors.New("could not display the GitHub registration link")
	}
	select {
	case code := <-codes:
		return code, nil
	case <-ctx.Done():
		return "", ctx.Err()
	case <-done:
		return "", errors.New("GitHub registration listener stopped")
	}
}
