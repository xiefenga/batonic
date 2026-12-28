package gitlab

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// glab forwards PRIVATE-TOKEN across redirects, even to another port.
// Give it a process-local secret instead. Only the fixed upstream request
// gets the project token. RoundTrip never follows redirects.
func (p *ProcessEnv) configureProxy(ctx context.Context, origin *url.URL, b Binding, token, gitSecret string, transport http.RoundTripper) error {
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	addr := listener.Addr().String()
	dir := filepath.Join(p.dir, "glab")
	config := fmt.Sprintf("host: %q\nhosts:\n  %q:\n    api_host: %q\n    api_protocol: http\n    git_protocol: %s\n", origin.Host, origin.Host, addr, origin.Scheme)
	if err = os.Mkdir(dir, 0700); err == nil {
		err = os.WriteFile(filepath.Join(dir, "config.yml"), []byte(config), 0600)
	}
	if err != nil {
		_ = listener.Close()
		return err
	}
	secret := rand.Text()
	proxy := httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(origin)
			r.Out.Header.Del("Authorization")
			r.Out.Header.Del("X-Batonic-Git")
			if strings.HasPrefix(r.In.URL.Path, "/git/") {
				r.Out.Header.Del("Private-Token")
				r.Out.SetBasicAuth(b.Bot.Username, token)
				r.Out.URL.Path = "/" + b.Repository + ".git" + strings.TrimPrefix(r.In.URL.Path, "/git")
				return
			}
			r.Out.Header.Set("Private-Token", token)
		},
		ModifyResponse: func(r *http.Response) error {
			if r.StatusCode >= 300 && r.StatusCode < 400 {
				return errors.New("GitLab redirect refused")
			}
			return nil
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}
	p.server = &http.Server{Addr: addr, ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api := strings.HasPrefix(r.URL.Path, "/api/") && r.Header.Get("Private-Token") == secret
		git := b.CAPEM != "" && r.Header.Get("X-Batonic-Git") == gitSecret && b.gitRequest(r)
		if r.Host != addr || r.URL.IsAbs() || (!api && !git) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		proxy.ServeHTTP(w, r)
	})}
	p.Env = append(p.Env, "GLAB_CONFIG_DIR="+dir, "GITLAB_TOKEN="+secret, "GLAB_CHECK_UPDATE=false", "GLAB_SEND_TELEMETRY=0")
	go func() { _ = p.server.Serve(listener) }()
	return nil
}

// gitRequest permits only smart HTTP discovery and RPCs for this role.
func (b Binding) gitRequest(r *http.Request) bool {
	allowed := func(service string) bool {
		return r.Method == http.MethodGet && r.RequestURI == "/git/info/refs?service="+service ||
			r.Method == http.MethodPost && r.RequestURI == "/git/"+service
	}
	return allowed("git-upload-pack") || b.Role == "Coder" && allowed("git-receive-pack")
}
