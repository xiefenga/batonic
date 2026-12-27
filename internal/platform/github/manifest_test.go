package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

func visit(t *testing.T, link string, expected int) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, link, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != expected || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected loopback response %d %v", resp.StatusCode, err)
	}
	return string(data)
}

func TestRegistration(t *testing.T) {
	key := testKey(t)
	for _, tc := range []struct {
		role   Role
		owner  int64
		suffix string
	}{
		{Coder, 1, ""}, {Reviewer, 1, "x1"}, {Coder, 9, ""},
	} {
		t.Run(fmt.Sprintf("%s-owner%d", tc.role, tc.owner), func(t *testing.T) {
			opts := Registration{Username: "alex", OwnerID: 1, Role: tc.role, Suffix: tc.suffix}
			name := "alex Batonic " + string(tc.role)
			if tc.suffix != "" {
				name += " " + tc.suffix
			}
			a := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST /app-manifests/secret/conversions":
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{"id": 2, "slug": "test", "name": name, "owner": map[string]int64{"id": tc.owner}, "permissions": tc.role.permissions(false), "pem": string(key)})
				case "GET /users/test[bot]":
					_, _ = fmt.Fprint(w, `{"id":3,"type":"Bot","login":"test[bot]"}`)
				default:
					t.Error("unexpected endpoint")
				}
			})
			show := func(link string) error {
				if !strings.HasPrefix(link, "http://127.0.0.1:") {
					t.Fatal("unexpected callback host")
				}
				page := visit(t, link, 200)
				state := regexp.MustCompile(`https://github.com/settings/apps/new\?state=([^"]+)`).FindStringSubmatch(page)
				manifest := regexp.MustCompile(`name="manifest" value="([^"]+)"`).FindStringSubmatch(page)
				if len(state) != 2 || len(state[1]) < 20 || len(manifest) != 2 {
					t.Fatal("missing manifest or state")
				}
				var m struct {
					Name        string
					Public      bool
					Redirect    string            `json:"redirect_url"`
					Permissions map[string]string `json:"default_permissions"`
				}
				if err := json.Unmarshal([]byte(html.UnescapeString(manifest[1])), &m); err != nil {
					t.Fatal(err)
				}
				if m.Name != name || m.Public || !maps.Equal(m.Permissions, tc.role.permissions(false)) || strings.Contains(page, "hook_attributes") {
					t.Fatal("incorrect manifest")
				}
				if !strings.HasPrefix(m.Redirect, "http://127.0.0.1:") {
					t.Fatal("nonlocal redirect")
				}
				visit(t, m.Redirect+"?state=bad&code=secret", 400)
				callback := m.Redirect + "?state=" + state[1] + "&code=secret"
				visit(t, callback+"&state=bad", 400)
				if strings.Contains(visit(t, callback, 200), "secret") {
					t.Fatal("callback echoed the registration code")
				}
				visit(t, callback, 410)
				return nil
			}
			saved := false
			app, err := a.register(t.Context(), opts, show, func(ctx context.Context, app App, pem []byte) error {
				saved = true
				if !bytes.Equal(pem, key) || app.Role != tc.role || app.BotID != 3 || app.AppID != 2 {
					t.Fatal("unexpected credential")
				}
				return nil
			})
			if tc.owner != opts.OwnerID {
				if err == nil || saved {
					t.Fatal("accepted mismatched owner")
				}
				return
			}
			if err != nil || !saved || app.InstallURL() != "https://github.com/apps/test/installations/new" {
				t.Fatalf("registration: %v", err)
			}
		})
	}
}

func TestLongNameAndTimeout(t *testing.T) {
	opts := Registration{Username: strings.Repeat("a", 39), OwnerID: 1, Role: Reviewer, Suffix: "a1"}
	name, err := opts.name()
	if err != nil || len(name) > 34 || !strings.HasSuffix(name, " Batonic Reviewer a1") {
		t.Fatalf("name %q %v", name, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := manifestCode(ctx, opts, name, func(string) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout: %v", err)
	}
}
