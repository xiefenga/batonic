package gitlab

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/workspace"
)

func tlsFixture(t *testing.T, address string, handler http.Handler, self, expired, wrongIP bool) (*httptest.Server, string) {
	t.Helper()
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", address)
	if err != nil {
		if strings.HasPrefix(address, "[") {
			t.Skipf("IPv6 unavailable: %v", err)
		}
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	_ = server.Listener.Close()
	server.Listener = listener
	t.Cleanup(server.Close)
	key := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	rootKey, leafKey := key(), key()
	now := time.Now()
	root := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	root.Subject.CommonName = "Fixture CA"
	ip := listener.Addr().(*net.TCPAddr).IP
	if wrongIP {
		ip = net.ParseIP("192.0.2.1")
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: root.NotBefore, NotAfter: root.NotAfter, IPAddresses: []net.IP{ip}, DNSNames: []string{"localhost"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if expired {
		leaf.NotAfter = now.Add(-time.Minute)
	}
	if self {
		root, rootKey = leaf, leafKey
	}
	sign := func(c *x509.Certificate, k *ecdsa.PrivateKey) []byte {
		der, err := x509.CreateCertificate(rand.Reader, c, root, &k.PublicKey, rootKey)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	der := sign(leaf, leafKey)
	ca := der
	if !self {
		ca = sign(root, rootKey)
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: leafKey}}}
	server.StartTLS()
	return server, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca}))
}

func TestProjectTLS(t *testing.T) {
	for _, tc := range []struct {
		name, addr             string
		self, expired, wrongIP bool
	}{
		{"enterprise", "127.0.0.1:0", false, false, false},
		{"self", "127.0.0.1:0", true, false, false},
		{"ipv6", "[::1]:0", false, false, false},
		{"expired", "127.0.0.1:0", false, true, false},
		{"wrongIP", "127.0.0.1:0", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server, ca := tlsFixture(t, tc.addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Header.Get("PRIVATE-TOKEN") != "synthetic" {
					t.Error("unexpected credential")
				}
				_, _ = fmt.Fprint(w, "{}")
			}), tc.self, tc.expired, tc.wrongIP)
			_, other := tlsFixture(t, "127.0.0.1:0", http.NotFoundHandler(), false, false, false)
			for _, roots := range []string{"", other, ca, ""} {
				b := Binding{Project: Project{Host: server.URL, Repository: "team/demo", Owner: "alex", CAPEM: roots}, ProjectID: 41, OwnerID: 1, Bot: Bot{ID: 2}, Role: "Coder"}
				reader, err := NewReader(b, "synthetic")
				if err != nil {
					t.Fatal(err)
				}
				before := requests.Load()
				_, err = reader.get(t.Context(), "issues", &struct{}{})
				want := roots == ca && !tc.expired && !tc.wrongIP
				if (err == nil) != want || (requests.Load() > before) != want {
					t.Fatalf("expected verified request %v, got %v", want, err)
				}
			}
		})
	}
}

func TestRoleTLS(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0", "localhost.:0"} {
		t.Run(addr, func(t *testing.T) {
			for _, role := range []string{"Coder", "Reviewer"} {
				t.Run(role, func(t *testing.T) {
					testRoleTLS(t, addr, role)
				})
			}
		})
	}
}

func testRoleTLS(t *testing.T, addr, role string) {
	var gitSeen, glabSeen atomic.Bool
	token := "synthetic-" + role
	listen := addr
	if addr == "localhost.:0" {
		listen = "127.0.0.1:0"
	}
	server, ca := tlsFixture(t, listen, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/team/demo.git/info/refs":
			user, password, ok := r.BasicAuth()
			if !ok {
				w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
				w.WriteHeader(401)
				return
			}
			if user != role || password != token || r.Header.Get("X-Batonic-Git") != "" {
				t.Error("unexpected Git credential")
			}
			gitSeen.Store(true)
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = fmt.Fprint(w, "001e# service=git-upload-pack\n00000000")
		case "/api/v4/user":
			if r.Header.Get("Private-Token") != token {
				t.Error("unexpected glab credential")
			}
			glabSeen.Store(true)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "{}")
		default:
			t.Error("unexpected path")
		}
	}), role == "Reviewer", false, false)
	b := Binding{Project: Project{Host: server.URL, Repository: "team/demo", CAPEM: ca}, Role: role, Bot: Bot{Username: role, Name: role, Email: "bot@example.org"}}
	if addr == "localhost.:0" {
		b.Host = strings.Replace(b.Host, "127.0.0.1", "localhost.", 1)
	}
	client, err := b.client()
	if err != nil {
		t.Fatal(err)
	}
	env, err := b.environment(t.Context(), token, "Alex", "alex@example.org", os.Environ(), client.Transport)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = env.Close() }()
	remote := b.Host + "/team/demo.git"
	if roleGit(t, env, env.dir, "", "config", "--get-urlmatch", "http.sslCAInfo", b.Host+"/team/other.git").Run() == nil {
		t.Fatal("Git trust escaped the project")
	}
	for _, suffix := range []string{"", "/", ".git", ".git/"} {
		gitSeen.Store(false)
		if err := roleGit(t, env, env.dir, "", "ls-remote", b.Host+"/team/demo"+suffix).Run(); err != nil || !gitSeen.Load() {
			t.Errorf("Git TLS with suffix %q: %v", suffix, err)
		}
	}
	for _, bad := range []string{b.Host + "/team/other.git", strings.Replace(remote, "://", "://personal@", 1)} {
		if roleGit(t, env, env.dir, "url="+bad+"\n\n", "credential", "fill").Run() == nil {
			t.Error("credential escaped binding")
		}
	}
	t.Run("glab", func(t *testing.T) {
		exe, err := exec.LookPath("glab")
		if err != nil {
			t.Skip("install glab to test TLS")
		}
		cmd := exec.CommandContext(t.Context(), exe, "api", "user")
		cmd.Env = env.Env
		cmd.Dir = t.TempDir()
		if err := cmd.Run(); err != nil || !glabSeen.Load() {
			t.Errorf("glab TLS: %v", err)
		}
	})
}

func TestTrustSources(t *testing.T) {
	dir := t.TempDir()
	_, ca := tlsFixture(t, "127.0.0.1:0", http.NotFoundHandler(), true, false, false)
	outside := t.TempDir()
	write := func(dir, data string) string {
		path := filepath.Join(dir, "ca.pem")
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	path := write(outside, ca)
	if got, err := LoadCA(path, dir); err != nil || got != ca {
		t.Fatal("valid PEM failed")
	}
	link := filepath.Join(outside, "link")
	if os.Symlink(path, link) == nil {
		if _, err := LoadCA(link, dir); err == nil {
			t.Fatal("accepted symlink")
		}
	}
	hard := filepath.Join(outside, "hard")
	if os.Link(write(dir, ca), hard) == nil {
		if _, err := LoadCA(hard, dir); err == nil {
			t.Fatal("accepted hard link")
		}
	}
	for _, bad := range []string{dir, write(dir, ca), "ca.pem", filepath.Join(outside, "missing")} {
		if _, err := LoadCA(bad, dir); err == nil {
			t.Error("accepted unsafe source")
		}
	}
	for _, data := range []string{"", "garbage", ca + "junk", "-----BEGIN CERTIFICATE-----\n" + ca, ca + "-----BEGIN PRIVATE KEY-----\nAQ==\n-----END PRIVATE KEY-----\n"} {
		if _, err := LoadCA(write(outside, data), dir); err == nil {
			t.Error("accepted malformed bundle")
		}
	}
	if (Project{Host: "http://gitlab", AllowHTTP: true, CAPEM: ca}).ValidOrigin() {
		t.Fatal("accepted HTTP CA")
	}
}

func TestRepositoryTLSOverrides(t *testing.T) {
	dir := gitConfigFixture(t)
	for _, key := range []string{"sslCAInfo", "sslCAPath", "sslVerify"} {
		if err := os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("[http \"https://gitlab/team/demo.git\"]\n "+key+" = false\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := workspace.CheckRemoteProxies(t.Context(), dir); err == nil {
			t.Fatal("accepted repository TLS override")
		}
	}
}

func TestRoleRejectsUntrustedServer(t *testing.T) {
	_, ca := tlsFixture(t, "127.0.0.1:0", http.NotFoundHandler(), false, false, false)
	other, _ := tlsFixture(t, "127.0.0.1:0", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request reached a server with an unrelated root")
	}), false, false, false)
	b := Binding{Project: Project{Host: other.URL, Repository: "team/demo", CAPEM: ca}, Role: "Reviewer", Bot: Bot{Username: "reviewer"}}
	client, err := b.client()
	if err != nil {
		t.Fatal(err)
	}
	base := append(os.Environ(), "SSL_CERT_FILE=untrusted", "SSL_CERT_DIR=untrusted", "GIT_SSL_CAINFO=untrusted", "GIT_SSL_NO_VERIFY=untrusted")
	env, err := b.environment(t.Context(), "synthetic", "", "", base, client.Transport)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = env.Close() }()
	if strings.Contains(strings.Join(env.Env, "\n"), "=untrusted") {
		t.Fatal("inherited TLS overrides")
	}
	if roleGit(t, env, env.dir, "", "ls-remote", b.Host+"/team/demo.git").Run() == nil {
		t.Fatal("Git trusted the wrong root")
	}
	t.Run("glab", func(t *testing.T) {
		exe, err := exec.LookPath("glab")
		if err != nil {
			t.Skip("install glab to test TLS")
		}
		cmd := exec.CommandContext(t.Context(), exe, "api", "user")
		cmd.Env = env.Env
		cmd.Dir = t.TempDir()
		if cmd.Run() == nil {
			t.Fatal("glab trusted the wrong root")
		}
	})
}

// Keep both the registered origin and the explicit default port off the
// network. A successful control proves the helper reaches the transport.
func TestGitExactTrust(t *testing.T) {
	server, ca := tlsFixture(t, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/team/demo.git/info/refs" {
			t.Error("unexpected Git request")
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_, _ = fmt.Fprint(w, "001e# service=git-upload-pack\n00000000")
	}), false, false, false)
	for _, host := range []string{"https://gitlab", "https://gitlab:443"} {
		b := Binding{Project: Project{Host: host, Repository: "team/demo", CAPEM: ca}, Role: "Reviewer", Bot: Bot{Username: "fixture"}}
		var calls atomic.Int32
		transport := gitFixtureTransport(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			if req.URL.Scheme+"://"+req.URL.Host != host {
				t.Error("wrong origin")
			}
			req.URL.Host = server.Listener.Addr().String()
			return server.Client().Transport.RoundTrip(req)
		})
		env, err := b.environment(t.Context(), "synthetic", "", "", os.Environ(), transport)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = env.Close() })
		repo := host + "/team/demo"
		if err := roleGit(t, env, env.dir, "", "ls-remote", repo+".git").Run(); err != nil || calls.Load() != 1 {
			t.Fatalf("control failed: %v", err)
		}
		other := "https://gitlab:443"
		if host == other {
			other = "https://gitlab"
		}
		for _, bad := range []string{other + "/team/demo.git", repo + "/other.git", repo + ".git/nested.git", repo + "2.git", repo + "?query", repo + "#fragment", repo + "/../demo.git", "http://gitlab/team/demo.git"} {
			if roleGit(t, env, env.dir, "", "config", "--get-urlmatch", "http.sslCAInfo", bad).Run() == nil {
				t.Errorf("exposed CA to %s", bad)
			}
			if roleGit(t, env, env.dir, "", "ls-remote", bad).Run() == nil || calls.Load() != 1 {
				t.Errorf("allowed %s", bad)
			}
		}
	}
}

type gitFixtureTransport func(*http.Request) (*http.Response, error)

func (f gitFixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestGitProxyRequests(t *testing.T) {
	for _, role := range []string{"Reviewer", "Coder"} {
		b := Binding{Role: role}
		for _, tc := range []struct {
			method, target string
			allowed        bool
		}{
			{"GET", "/git/info/refs?service=git-upload-pack", true},
			{"POST", "/git/git-upload-pack", true},
			{"GET", "/git/info/refs?service=git-receive-pack", role == "Coder"},
			{"POST", "/git/git-receive-pack", role == "Coder"},
			{"GET", "/git/nested/info/refs?service=git-upload-pack", false},
			{"POST", "/git/git-upload-pack?x", false},
			{"GET", "/git/git-upload-pack", false},
		} {
			if b.gitRequest(httptest.NewRequestWithContext(t.Context(), tc.method, tc.target, nil)) != tc.allowed {
				t.Errorf("%s %s %s", role, tc.method, tc.target)
			}
		}
	}
}

func TestRepositoryCannotRewriteGitTransport(t *testing.T) {
	dir := gitConfigFixture(t)
	for _, key := range []string{"insteadOf", "pushInsteadOf"} {
		config := "[url \"batonic::https://gitlab/team/demo.git\"]\n " + key + " = https://gitlab:443/team/demo.git\n"
		if err := os.WriteFile(filepath.Join(dir, ".git", "config"), []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		if err := workspace.CheckRemoteProxies(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "URL rewrites") {
			t.Errorf("expected %s rejection, got %v", key, err)
		}
	}
}
