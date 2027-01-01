package gitlab

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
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
	"regexp"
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
			r.Out.Header.Del("X-HTTP-Method-Override")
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
		git := (p.run != nil || b.CAPEM != "") && r.Header.Get("X-Batonic-Git") == gitSecret && b.gitRequest(r)
		if r.Host != addr || r.URL.IsAbs() || (!api && !git) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		apiWrite := api && r.Method != http.MethodGet && r.Method != http.MethodHead
		note := apiWrite && p.run != nil && p.run.Review != nil && r.Method == http.MethodPost && p.run.Discussion != nil && strings.HasSuffix(r.URL.EscapedPath(), "/discussions")
		var key [32]byte
		if note {
			// Keep only a fingerprint of the request in the live prompt.
			data, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
			if err != nil || len(data) > 1<<20 {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(data))
			key = sha256.Sum256(append([]byte(r.URL.Query().Encode()+"\x00"), data...))
		}
		if p.run != nil && (apiWrite || git && strings.Contains(r.RequestURI, "git-receive-pack")) {
			if !p.run.Authorize(r.Context()) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		if apiWrite && p.run != nil {
			prefix := fmt.Sprintf("/api/v4/projects/%d/merge_requests", b.ProjectID)
			if p.run.PullRequest > 0 {
				prefix = fmt.Sprintf("%s/%d", prefix, p.run.PullRequest)
			}
			if s := p.run.Review; s != nil {
				if r.Method == http.MethodPost && r.RequestURI == prefix+"/approve" && p.run.Submission != nil {
					p.run.Submission(r.Context())
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if r.Method == http.MethodPost && r.RequestURI == prefix+"/approve?sha="+s.round.HeadSHA {
					if s.approve(r.Context(), p.run.Submission) != nil {
						w.WriteHeader(http.StatusConflict)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"id":%d}`, s.mrID)
					return
				}
			}
			if !allowedWrite(r, prefix, p.run.Purpose) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		if note {
			confirm := p.run.Discussion(r.Context(), key)
			if confirm == nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			// Inspect only this response, before the client can start an approval.
			discussionProxy := proxy
			discussionProxy.ModifyResponse = func(resp *http.Response) error {
				if err := proxy.ModifyResponse(resp); err != nil {
					return err
				}
				if blocking, ok := p.run.Review.discussionResponse(resp); ok {
					confirm(blocking)
				}
				return nil
			}
			discussionProxy.ServeHTTP(w, r)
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

// Only the Coder opens MRs and replies. Reviewers publish or resolve
// discussions on their assigned MR. Approval uses the guarded route above.
func allowedWrite(r *http.Request, prefix, purpose string) bool {
	path, ok := strings.CutPrefix(r.URL.EscapedPath(), prefix)
	if !ok {
		return false
	}
	switch purpose {
	case "implement":
		return r.Method == http.MethodPost && path == ""
	case "repair":
		return r.Method == http.MethodPost && regexp.MustCompile(`^/discussions/[a-zA-Z0-9_-]+/notes$`).MatchString(path)
	case "review":
		return r.Method == http.MethodPost && path == "/discussions" || r.Method == http.MethodPut && regexp.MustCompile(`^/discussions/[a-zA-Z0-9_-]+$`).MatchString(path)
	default:
		return false
	}
}

// discussionResponse preserves the upstream body for glab. Incomplete,
// oversized or unattributable responses leave the write fenced.
func (s *ReviewSession) discussionResponse(resp *http.Response) (blocking, confirmed bool) {
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return false, false
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(data), resp.Body), resp.Body}
	var d discussion
	if err != nil || len(data) > limit || json.Unmarshal(data, &d) != nil || d.ID == "" || len(d.Notes) != 1 {
		return false, false
	}
	n := d.Notes[0]
	if n.ID <= 0 || n.System == nil || *n.System || n.Author.ID != s.reviewer || n.Position == nil || n.Position.Head != s.round.HeadSHA {
		return false, false
	}
	blocking, err = blockingFinding(n.Body, len(n.Suggestions) > 0)
	return blocking, err == nil
}
