package gitlab

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/credential"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/zalando/go-keyring"
)

func TestVerifyProject(t *testing.T) {
	advertised := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request reached advertised origin")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer advertised.Close()
	for _, tc := range []struct {
		field, replace string
		warn           bool
	}{
		{"", "", false}, {"/wrong", "", false},
		{`"access_level":30`, `"access_level":20`, false},
		{`"path_with_namespace":"team/sub/demo"`, `"path_with_namespace":"other/demo"`, false},
		{"project_41_bot_", "project_42_bot_", false},
		{`"bot":true`, `"bot":false`, false},
		{"alex Batonic", "other Batonic", false},
		{"api", "read_api", false},
		{`"user_id":`, `"user_id":9`, false},
		{`"username":"alex"`, `"username":"bob"`, false},
		{`"can_push":false`, `"can_push":true`, true},
		{`"protected":true`, `"protected":false`, true},
		{"redirect", "", false},
		{"cleartext", "", false}, {"proxy", "", false}, {"strict", "", false},
	} {
		t.Run(tc.field, func(t *testing.T) {
			newServer := httptest.NewTLSServer
			if tc.field == "cleartext" {
				newServer = httptest.NewServer
			}
			server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				role, ok := strings.CutPrefix(r.Header.Get("Private-Token"), "secret-")
				if !ok || r.Method != "GET" {
					t.Error("missing authentication or unexpected write")
					return
				}
				if tc.field == "redirect" {
					http.Redirect(w, r, advertised.URL+"/secret", http.StatusFound)
					return
				}
				id, scope := 2, "write_repository"
				if role == "Reviewer" {
					id, scope = 3, "read_repository"
				}
				var body string
				switch strings.TrimPrefix(r.URL.Path, "/api/v4/") {
				case "projects/team/sub/demo":
					if !strings.Contains(r.RequestURI, "team%2Fsub%2Fdemo") {
						t.Error("unescaped project")
					}
					body = `{"id":41,"path_with_namespace":"team/sub/demo","http_url_to_repo":"https://` + r.Host + `/team/sub/demo.git","default_branch":"main","permissions":{"project_access":{"access_level":30}}}`
					if tc.field == "cleartext" {
						body = strings.ReplaceAll(body, "https://", "http://")
					}
					if tc.field == "proxy" || tc.field == "strict" {
						body = strings.ReplaceAll(body, "https://"+r.Host, advertised.URL)
					}
					if tc.field == "/wrong" {
						body = strings.ReplaceAll(body, r.Host, "wrong.example")
					}
				case "user":
					body = fmt.Sprintf(`{"id":%d,"bot":true,"name":"alex Batonic %s","username":"project_41_bot_%d","state":"active","email":"bot%d@example.org"}`, id, role, id, id)
				case "users":
					if r.URL.Query().Get("humans") == "true" {
						body = `[{"id":1,"username":"alex","state":"active"}]`
					} else if r.URL.Query().Get("exclude_humans") == "true" {
						body = fmt.Sprintf(`[{"id":%d,"username":"project_41_bot_%d"}]`, id, id)
					}
				case "personal_access_tokens/self":
					body = fmt.Sprintf(`{"user_id":%d,"active":true,"scopes":["api","%s"]}`, id, scope)
				case "projects/team/sub/demo/repository/branches/main":
					body = `{"protected":true,"can_push":false,"developers_can_merge":false}`
				default:
					t.Error("unexpected endpoint")
				}
				if tc.field != "" {
					body = strings.ReplaceAll(body, tc.field, tc.replace)
				}
				_, _ = fmt.Fprint(w, body)
			}))
			defer server.Close()
			p := Project{Host: server.URL, AllowHTTP: tc.field == "cleartext", Repository: "team/sub/demo", Owner: "alex", AllowAdvertisedOriginMismatch: tc.field == "proxy" || tc.field == "redirect"}
			for _, role := range []string{"Coder", "Reviewer"} {
				b, warnings, err := p.verify(t.Context(), server.Client(), role, "secret-"+role)
				if tc.field != "" && tc.field != "proxy" && tc.field != "cleartext" && !tc.warn {
					if err == nil || strings.Contains(err.Error(), "secret") {
						t.Fatal("invalid response accepted or leaked")
					}
				} else if err != nil || b.OwnerID != 1 || b.ProjectID != 41 || b.Bot.Name != "alex Batonic "+role || (len(warnings) > 0) != tc.warn {
					t.Fatalf("verification: %v %v %v", b, warnings, err)
				} else if tc.field == "proxy" || tc.field == "cleartext" {
					testProxyStart(t, server.Client(), b, advertised.URL)
				}
			}
		})
	}
}

func TestRepositoryPath(t *testing.T) {
	const host = "https://gitlab.example.com"
	if RepositoryPath(host, host+"/team/group/repo.git") != "team/group/repo" {
		t.Fatal("nested group")
	}
	for _, remote := range []string{"https://secret@gitlab.example.com/a/b", host + ".evil/a/b", host + "/a/../b", host + "/a/b?token", "http://gitlab.example.com/a/b"} {
		if RepositoryPath(host, remote) != "" {
			t.Error("unsafe remote")
		}
	}
}

func TestAdvertisedCloneURL(t *testing.T) {
	p := Project{Host: "https://trusted.example", Repository: "team/sub/demo", AllowAdvertisedOriginMismatch: true}
	const suffix = "/team/sub/demo.git"
	for _, origin := range []string{"http://gitlab:8080", "https://internal.example"} {
		if !p.matchesCloneURL(origin + suffix) {
			t.Errorf("rejected %s", origin)
		}
	}
	for _, raw := range []string{
		"ssh://gitlab" + suffix, "http:///team/sub/demo.git", "http://user:pass@gitlab" + suffix,
		"http://@gitlab" + suffix, "http://gitlab:99999" + suffix, "http://gitlab" + suffix + "?",
		"http://gitlab" + suffix + "#frag", "http://gitlab" + suffix + "?query", "http://gitlab" + suffix + "#",
		"http://gitlab/team/demo.git", "http://gitlab/Team/sub/demo.git", "http://gitlab/team/sub/demo",
		"http://gitlab/team%2Fsub/demo.git", "http://gitlab/team/sub/%64emo.git",
		"http://gitlab/team/%252e%252e/sub/demo.git", "http://gitlab/team/../sub/demo.git",
		"http://gitlab/team//sub/demo.git", "http://gitlab/" + suffix,
	} {
		if p.matchesCloneURL(raw) {
			t.Errorf("accepted %q", raw)
		}
	}
}

func testProxyStart(t *testing.T, client *http.Client, b Binding, advertised string) {
	t.Helper()
	keyring.MockInit()
	defer keyring.MockRestore()
	key := credential.GitLabToken{Host: b.Host, AllowHTTP: b.AllowHTTP, ProjectID: b.ProjectID, OwnerID: b.OwnerID, BotID: b.Bot.ID, Role: b.Role, Version: "test"}
	if err := key.Set("secret-" + b.Role); err != nil {
		t.Fatal(err)
	}
	dir := gitConfigFixture(t)
	start := func() error {
		env, err := b.start(t.Context(), client, dir, key, "Alex", "alex@example.org", nil)
		if err != nil {
			return err
		}
		defer func() { _ = env.Close() }()
		if !slices.Contains(env.Env, "GITLAB_URI="+b.Host) || strings.Contains(strings.Join(env.Env, "\n"), advertised) {
			t.Fatal("unexpected role origin")
		}
		return nil
	}
	if err := start(); err != nil {
		t.Fatal(err)
	}
	b.ProjectID++
	key.ProjectID++
	if err := key.Set("secret-" + b.Role); err != nil {
		t.Fatal(err)
	}
	if start() == nil {
		t.Fatal("started with a replaced project")
	}
}

func TestTransportPolicy(t *testing.T) {
	for _, host := range []string{"gitlab", "[::1]", "[2001:db8::1]:8443", "git.internal:8443", "192.168.1.5:8080", "127.0.0.1", "lab-1.example:65535"} {
		for _, scheme := range []string{"http", "https"} {
			p := Project{Host: scheme + "://" + host, AllowHTTP: scheme == "http", Repository: "team/demo", Owner: "alex"}
			remote := p.Host + "/team/demo.git"
			if p.RepositoryPath(remote) != p.Repository {
				t.Errorf("rejected %s", remote)
			}
			p.AllowHTTP = !p.AllowHTTP
			if p.RepositoryPath(remote) != "" {
				t.Error("accepted incompatible transport")
			}
			b := Binding{Project: p, Role: "Coder", ProjectID: 1, OwnerID: 2, Bot: Bot{ID: 3}}
			if _, err := NewReader(b, "synthetic"); err == nil {
				t.Error("reader ignored transport policy")
			}
		}
	}
	for _, host := range []string{"github.com", "a:", "a:0", "a:00080", "a:65536", "a:+80", "a:80:80", "a#", "a?", "a/", "a%2fb", "@gitlab", "a@b", "a..b", "-a", "a-", "a.", "127.1", "0x7f.1", "0177.0.0.1", "256.1.1.1", "2130706433", "::1", "[::1]:", "[::1]:080", "[::1]x", "[::ffff:127.0.0.1]", "[fe80::1%25en0]", "[127.0.0.1]", "[2001:0db8::1]", "[2001:DB8::1]", "a\\b", "a\nb"} {
		if (Project{Host: "http://" + host, AllowHTTP: true}).ValidOrigin() {
			t.Errorf("ambiguous host %q", host)
		}
	}
}

func TestAbsoluteDNSOrigin(t *testing.T) {
	for _, port := range []string{"", ":8443"} {
		p := Project{Host: "https://gitlab.example." + port}
		if p.RepositoryPath(p.Host+"/team/demo.git") != "team/demo" ||
			p.RepositoryPath("https://gitlab.example"+port+"/team/demo.git") != "" {
			t.Fatal("expected an exact absolute DNS origin match")
		}
	}
	for _, host := range []string{".", "github.com.", "gitlab.example..", "127.0.0.1.", "127.1.", "0x7f.1.", "0177.0.0.1.", "2130706433."} {
		if (Project{Host: "https://" + host}).ValidOrigin() {
			t.Errorf("accepted %q", host)
		}
	}
}

func TestIPv6OriginBinding(t *testing.T) {
	p := Project{Host: "https://[2001:db8::1]:8443", Repository: "team/sub/demo"}
	for _, bad := range []string{"https://[2001:db8:0:0:0:0:0:1]:8443", "https://[2001:db8::1]", "https://[2001:db8::1]:443", "https://[2001:db8::2]:8443", "http://[2001:db8::1]:8443"} {
		remote := bad + "/team/sub/demo.git"
		if p.RepositoryPath(remote) != "" || p.matchesCloneURL(remote) {
			t.Fatal("accepted different origin")
		}
	}
	p.AllowAdvertisedOriginMismatch = true
	if !p.matchesCloneURL("http://[::1]:8080/team/sub/demo.git") {
		t.Fatal("rejected advertised IPv6 origin")
	}
	for _, suffix := range []string{"/team/demo.git", "/team%2Fsub/demo.git", "/team/sub/demo.git#", "/team/../demo.git"} {
		if p.matchesCloneURL("http://[::1]"+suffix) || p.RepositoryPath(p.Host+suffix) == p.Repository {
			t.Fatal("accepted changed path")
		}
	}
}

func TestVerifyCoderReadFailure(t *testing.T) {
	for _, code := range []int{503, 429, 403} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(code)
				_, _ = fmt.Fprint(w, "secret")
			}))
			defer server.Close()
			b := Binding{Project: Project{Host: server.URL, AllowHTTP: true, Repository: "team/sub/demo", Owner: "alex"}, Role: "Coder", ProjectID: 41, OwnerID: 1, Bot: Bot{ID: 2}}
			reader, err := NewReader(b, "secret")
			if err != nil {
				t.Fatal(err)
			}
			err = reader.VerifyCoder(t.Context())
			if err == nil || platform.Retryable(err) != (code != 403) || strings.Contains(err.Error(), "secret") {
				t.Fatal(err)
			}
		})
	}
}

func TestPersonalBinding(t *testing.T) {
	var owner = "alex"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("Private-Token") != "" {
			t.Error("wrong authentication")
		}
		switch r.URL.Path {
		case "/api/v4/projects/team/demo":
			_, _ = fmt.Fprintf(w, `{"id":5,"path_with_namespace":"team/demo","http_url_to_repo":"http://%s/team/demo.git","default_branch":"main","permissions":{"group_access":{"access_level":40}}}`, r.Host)
		case "/api/v4/user":
			_, _ = fmt.Fprintf(w, `{"id":1,"state":"active","username":%q,"email":"alex@example.org","bot":false}`, owner)
		case "/api/v4/users":
			_, _ = fmt.Fprint(w, `[{"id":1,"username":"alex"}]`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer srv.Close()
	p := Project{Host: srv.URL, AllowHTTP: true, Personal: true, Repository: "team/demo"}
	b, _, err := p.Verify(t.Context(), "Coder", "fixture")
	if err != nil || b.OwnerID != 1 || b.Bot.ID != 1 || b.Owner != "alex" || b.ProjectID != 5 {
		t.Fatal(b, err)
	}
	if _, e := NewReader(b, "fixture"); e != nil {
		t.Fatal(e)
	}
	owner = "other"
	if _, _, e := b.Verify(t.Context(), "Coder", "fixture"); e == nil {
		t.Fatal("accepted drift")
	}
	if _, _, e := b.Verify(t.Context(), "Reviewer", "fixture"); e == nil {
		t.Fatal("self review")
	}
}
