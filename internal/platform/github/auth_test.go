package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type mockTransport func(*http.Request) (*http.Response, error)

func (f mockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func mockAPI(t *testing.T, handler http.HandlerFunc) api {
	return api{transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "api.github.com" {
			t.Errorf("unexpected API origin")
		}
		w := httptest.NewRecorder()
		handler(w, r)
		return w.Result(), nil
	})}
}

func testKey(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

func verifyJWT(t *testing.T, header string, key *rsa.PublicKey, now time.Time) {
	t.Helper()
	raw, ok := strings.CutPrefix(header, "Bearer ")
	parts := strings.Split(raw, ".")
	if !ok || len(parts) != 3 {
		t.Error("missing Bearer JWT")
		return
	}
	decode := base64.RawURLEncoding.DecodeString
	h, err := decode(parts[0])
	if err != nil || string(h) != `{"alg":"RS256","typ":"JWT"}` {
		t.Error("bad JWT header")
	}
	b, err := decode(parts[1])
	var claims struct {
		Iat, Exp int64
		Iss      string
	}
	if err != nil || json.Unmarshal(b, &claims) != nil || claims.Iss != "2" || claims.Iat != now.Unix()-60 || claims.Exp != now.Unix()+540 {
		t.Error("bad JWT claims")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	sig, err := decode(parts[2])
	if err != nil || rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil {
		t.Error("bad JWT signature")
	}
}

func testBinding(role Role) Binding {
	return Binding{Host: "github.com", Role: role, OwnerID: 1, AppID: 2, BotID: 3, InstallationID: 4, RepositoryID: 5}
}

func TestScopedTokens(t *testing.T) {
	key := testKey(t)
	for _, role := range []Role{Coder, Reviewer} {
		t.Run(string(role), func(t *testing.T) {
			s, err := NewTokenSource(testBinding(role), key)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			s.now = func() time.Time { return now }
			mints := 0
			s.api = mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/users/test[bot]" {
					if r.Header.Get("Authorization") != "" {
						t.Error("App JWT used outside App endpoint")
					}
					_, _ = fmt.Fprint(w, `{"id":3,"login":"test[bot]","type":"Bot"}`)
					return
				}
				verifyJWT(t, r.Header.Get("Authorization"), &s.key.PublicKey, now)
				switch r.Method + " " + r.URL.Path {
				case "GET /app":
					_ = json.NewEncoder(w).Encode(map[string]any{"id": 2, "slug": "test", "owner": map[string]int{"id": 1}, "permissions": role.permissions(false)})
				case "GET /app/installations/4":
					_, _ = fmt.Fprint(w, `{"id":4,"app_id":2,"repository_selection":"selected","suspended_at":null}`)
				case "POST /app/installations/4/access_tokens":
					mints++
					var body struct {
						IDs         []int64 `json:"repository_ids"`
						Permissions map[string]string
					}
					want := map[string]string{"contents": "read", "metadata": "read", "pull_requests": "write", "checks": "read", "statuses": "read", "actions": "read", "issues": "read"}
					if mints == 2 {
						want["pull_requests"] = "read"
					} else if role == Coder {
						want["contents"] = "write"
					}
					if json.NewDecoder(r.Body).Decode(&body) != nil || !slices.Equal(body.IDs, []int64{5}) || !maps.Equal(body.Permissions, want) {
						t.Error("wrong repository or permissions")
					}
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("synthetic-%d", mints), "expires_at": now.Add(time.Hour), "repositories": []map[string]int{{"id": 5}}, "permissions": body.Permissions})
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
				}
			})
			ctx := t.Context()
			var wg sync.WaitGroup
			for range 6 {
				wg.Go(func() {
					if token, err := s.Token(ctx); err != nil || token != "synthetic-1" {
						t.Errorf("first token: %v", err)
					}
				})
			}
			wg.Wait()
			if strings.Contains(fmt.Sprintf("%+v %#v", s, s), "synthetic-") {
				t.Fatal("formatted source exposed its credentials")
			}
			if token, err := s.PollingToken(ctx); err != nil || token != "synthetic-2" {
				t.Fatalf("polling token: %v", err)
			}
			now = now.Add(59 * time.Minute)
			if token, err := s.Token(ctx); err != nil || token != "synthetic-3" {
				t.Fatalf("renewal: %v", err)
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if token, err := s.Token(cancelled); !errors.Is(err, context.Canceled) || token != "" {
				t.Fatal("returned cached token on cancellation")
			}
			now = now.Add(time.Hour)
			s.api = mockAPI(t, func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, `{"id":42}`) })
			if token, err := s.Token(ctx); err == nil || token != "" {
				t.Fatal("renewal after identity change")
			}
		})
	}
}

func TestRejectCredentialMismatch(t *testing.T) {
	key := testKey(t)
	b := testBinding(Reviewer)
	b.Host = "api.github.com.other.test"
	if _, err := NewTokenSource(b, key); err == nil {
		t.Fatal("accepted wrong origin")
	}
	if _, err := NewTokenSource(testBinding(Coder), []byte("invalid")); err == nil {
		t.Fatal("accepted invalid key")
	}
	now := time.Now()
	permissions, _ := json.Marshal(Reviewer.permissions(false))
	responses := map[string]string{
		"/app":                               `{"id":2,"slug":"test","owner":{"id":1},"permissions":` + string(permissions) + `}`,
		"/users/test[bot]":                   `{"id":3,"login":"test[bot]","type":"Bot"}`,
		"/app/installations/4":               `{"id":4,"app_id":2,"suspended_at":null,"repository_selection":"selected"}`,
		"/app/installations/4/access_tokens": fmt.Sprintf(`{"token":"secret","repositories":[{"id":5}],"permissions":%s,"expires_at":%q}`, permissions, now.Add(time.Hour).Format(time.RFC3339)),
	}
	for _, tc := range []struct{ name, path, from, to string }{
		{"owner", "/app", `"id":1`, `"id":7`},
		{"bot", "/users/test[bot]", `"id":3`, `"id":8`},
		{"actor", "/users/test[bot]", "Bot", "User"},
		{"installation", "/app/installations/4", `"id":4`, `"id":9`},
		{"app", "/app/installations/4", `"app_id":2`, `"app_id":9`},
		{"suspended", "/app/installations/4", "null", `"2024-02-03T00:00:00Z"`},
		{"selection", "/app/installations/4", "selected", "all"},
		{"repository", "/app/installations/4/access_tokens", `"id":5`, `"id":6`},
		{"extra repository", "/app/installations/4/access_tokens", `{"id":5}`, `{"id":5},{"id":6}`},
		{"permission", "/app/installations/4/access_tokens", `"contents":"read"`, `"contents":"write"`},
		{"expiry", "/app/installations/4/access_tokens", now.Add(time.Hour).Format(time.RFC3339), now.Format(time.RFC3339)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewTokenSource(testBinding(Reviewer), key)
			if err != nil {
				t.Fatal(err)
			}
			s.api = mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
				resp := responses[r.URL.Path]
				if r.URL.Path == tc.path {
					resp = strings.ReplaceAll(resp, tc.from, tc.to)
				}
				_, _ = fmt.Fprint(w, resp)
			})
			if token, err := s.Token(t.Context()); err == nil || token != "" || strings.Contains(err.Error(), "secret") {
				t.Fatal("expected redacted error without a token")
			}
		})
	}
}

func TestRequestFailure(t *testing.T) {
	for _, scenario := range []string{"redirect", "transport", "cancel", "denied", "malformed"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch scenario {
				case "redirect":
					http.Redirect(w, r, "https://other.test/secret", http.StatusTemporaryRedirect)
				case "denied":
					http.Error(w, "secret", http.StatusForbidden)
				case "malformed":
					_, _ = fmt.Fprint(w, "secret")
				}
			})
			if scenario == "transport" || scenario == "cancel" {
				a.transport = mockTransport(func(r *http.Request) (*http.Response, error) {
					if scenario == "cancel" {
						cancel()
					}
					return nil, errors.New("secret")
				})
			}
			err := a.request(ctx, http.MethodGet, "/app", "secret", nil, &appInfo{})
			if err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatal("unredacted or missing failure")
			}
			if scenario == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatal("lost cancellation")
			}
		})
	}
}
