package daemon

import (
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/store"
	"github.com/zalando/go-keyring"
)

func TestMergerRegistration(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	ctx, home := t.Context(), t.TempDir()
	db, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Private-Token") != "fixture-Merger" {
			t.Error("unexpected write or credential")
			w.WriteHeader(403)
			return
		}
		data := map[string]string{
			"projects/team%2Fsub%2Fdemo": fmt.Sprintf(`{"id":41,"path_with_namespace":"team/sub/demo","http_url_to_repo":"https://%s/team/sub/demo.git","default_branch":"main","permissions":{"project_access":{"access_level":30}}}`, r.Host),
			"user":                       `{"id":9,"bot":true,"name":"alex Batonic Merger","username":"project_41_bot_9","state":"active","email":"bot9@example.org"}`,
			"users?username=project_41_bot_9&exclude_humans=true": `[{"id":9,"username":"project_41_bot_9"}]`,
			"users?username=alex&humans=true":                     `[{"id":1,"username":"alex","state":"active"}]`,
			"personal_access_tokens/self":                         `{"user_id":9,"active":true,"scopes":["api"]}`,
		}
		_, _ = fmt.Fprint(w, data[strings.TrimPrefix(r.RequestURI, "/api/v4/")])
	}))
	defer server.Close()
	p := offlineLabProject(t, server.URL)
	p.AllowHTTP = false
	p.AllowAdvertisedOriginMismatch = false
	p.CAPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	p.ID, err = db.RegisterGitLab(ctx, p, "")
	if err != nil {
		t.Fatal(err)
	}
	missing := func() {
		t.Helper()
		if _, err := NewMergeService(ctx, db, home, p.ID, nil); err == nil {
			t.Fatal("missing credential accepted")
		}
	}
	missing()
	var old store.MergerBinding
	for range 2 {
		if err := RegisterMerger(ctx, db, p.Path, 0, []byte("fixture-Merger\n")); err != nil {
			t.Fatal(err)
		}
		s, err := NewMergeService(ctx, db, home, p.ID, nil)
		if err != nil || s.Writer != nil || s.Observe != nil || s.reader == nil || s.Identity.MergerID != 9 {
			t.Fatal("unsafe recovery service", err)
		}
		b, err := db.Merger(ctx, p.ID)
		if err != nil || b.Generation == old.Generation {
			t.Fatal("rotation failed", err)
		}
		if old.Generation != "" {
			if _, err := mergerKey(s.Identity, old).Get(); err == nil {
				t.Fatal("retained retired key")
			}
			if err := mergerKey(s.Identity, b).Delete(); err != nil {
				t.Fatal(err)
			}
		}
		old = b
	}
	missing()
}
