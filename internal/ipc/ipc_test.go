package ipc

import (
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/store"
)

func start(t *testing.T, e Endpoint) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	s, err := e.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, cancel, nil, 2) }()
	return cancel, done
}

func joined(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown stalled")
	}
}

func TestLifecycle(t *testing.T) {
	e := Isolated(rand.Uint64())
	_, done := start(t, e)
	if other, err := e.Listen(t.Context()); err == nil {
		other.listener.close()
		t.Fatal("duplicate server")
	}
	for _, k := range []string{"HOME", "USERPROFILE", "BATONIC_HOME", "TMPDIR", "USER", "USERNAME", "UID"} {
		t.Setenv(k, t.TempDir())
	}
	var wg sync.WaitGroup
	for range maxClients * 2 {
		wg.Go(func() {
			r, err := e.Call(t.Context(), "status")
			if err != nil || r.Enabled != 2 {
				t.Errorf("status: %+v %v", r, err)
			}
		})
	}
	wg.Wait()
	if _, err := e.Call(t.Context(), "stop"); err != nil {
		t.Fatal(err)
	}
	joined(t, done)
	if _, err := e.Call(t.Context(), "status"); err == nil {
		t.Fatal("offline reply")
	}
	cancel, done := start(t, e)
	ctx, end := context.WithTimeout(t.Context(), 5*time.Second)
	defer end()
	for range maxClients {
		c, err := e.dial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		if _, err := io.WriteString(c, "v1 "); err != nil {
			t.Fatal(err)
		}
	}
	short, finish := context.WithTimeout(ctx, 100*time.Millisecond)
	defer finish()
	if _, err := e.Call(short, "status"); err == nil {
		t.Fatal("exceeded concurrency limit")
	}
	cancel()
	joined(t, done)
}

func TestBadRequests(t *testing.T) {
	e := Isolated(rand.Uint64())
	cancel, done := start(t, e)
	ctx, end := context.WithTimeout(t.Context(), 5*time.Second)
	defer end()
	for _, line := range []string{"stop\n", "v2 stop\n", "v1 stop now\n", "v1 stop\x00\n", "v1 /path\n", strings.Repeat("x", 32)} {
		c, err := e.dial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(c, line); err != nil {
			t.Fatal(err)
		}
		var b [1]byte
		if n, _ := c.Read(b[:]); n != 0 {
			t.Fatal("malformed request accepted")
		}
		_ = c.Close()
	}
	if _, err := e.Call(ctx, "status"); err != nil {
		t.Fatal(err)
	}
	cancel()
	joined(t, done)
}

func TestUntrustedReplies(t *testing.T) {
	for _, reply := range []string{
		`{"Command":"status","Enabled":1,"Projects":null,"Tasks":null,"More":false,"Secret":"x"}`,
		`{"Command":"status","Enabled":1,"Enabled":2,"Projects":null,"Tasks":null,"More":false}`,
		`{"Command":"stop","Enabled":0,"Projects":null,"Tasks":null,"More":false}`,
		strings.Repeat("x", maxResponse), ""} {
		e := Isolated(rand.Uint64())
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		s, err := e.Listen(ctx)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			client, finish := context.WithTimeout(ctx, 300*time.Millisecond)
			defer finish()
			_, err := e.Call(client, "status")
			if err == nil {
				t.Error("accepted invalid response")
			}
			done <- nil
		}()
		c, err := s.listener.accept(ctx)
		if err != nil || !c.authenticate(ctx) {
			cancel()
			t.Fatal("accept", err)
		}
		if _, err := readLine(c, 32); err != nil {
			cancel()
			t.Fatal(err)
		}
		if reply != "" {
			_, _ = io.WriteString(c, reply+"\n")
		}
		joined(t, done)
		_ = c.Close()
		s.listener.close()
		cancel()
	}
	r := Response{Command: "tasks", Tasks: []store.TaskSummary{{ID: 1, ProjectID: 1, Issue: 1, Version: 1, Phase: "secret\n"}}}
	if r.valid("tasks") {
		t.Fatal("unsafe phase")
	}
}

func TestControlProtocol(t *testing.T) {
	for _, key := range []string{"1.2.3", "0.2.3.4", "1.2.3.+4", "1.2.3.04", "1.2.3.4 ", "1.2.3.4\nstop", "1.2.3.9223372036854775808"} {
		if _, err := ParseControl("pause", key); err == nil {
			t.Fatal(key)
		}
	}
	c, err := ParseControl("pause", "1.2.3.4")
	if err != nil {
		t.Fatal(err)
	}
	var s Server
	calls := 0
	s.SetControl("home", func(_ context.Context, got Control) error {
		if got != c {
			t.Fatal(got)
		}
		calls++
		return nil
	})
	if s.control(t.Context(), c.command("other")) || !s.control(t.Context(), c.command("home")) || calls != 1 {
		t.Fatal("home binding")
	}
}

func TestStatusActivity(t *testing.T) {
	id := strings.Repeat("a", 32)
	for _, tc := range []struct {
		cmd   string
		ids   []string
		valid bool
	}{
		{"status", []string{id}, true}, {"status", []string{"invalid"}, false}, {"tasks", []string{id}, false}, {"status", make([]string, maxRows+1), false},
	} {
		r := Response{Command: tc.cmd, Activity: Activity{Active: tc.ids}}
		if r.valid(tc.cmd) != tc.valid {
			t.Fatalf("command %s, %d IDs", tc.cmd, len(tc.ids))
		}
	}
}

func TestRepairPreviewAndConfirmation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := Isolated(rand.Uint64())
	s, err := e.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c, err := ParseControl("check-repair", "1.42.7.9")
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("b", 64)
	s.SetRepairPreview("home", func(_ context.Context, request Control) (string, error) {
		if request != c {
			return "", errProtocol
		}
		return digest, nil
	})
	grant := c
	grant.Action, grant.Snapshot = "grant-repair", digest
	s.SetControl("home", func(_ context.Context, request Control) error {
		if request != grant {
			return errProtocol
		}
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, cancel, nil, 1) }()
	if _, err = e.RepairPreview(ctx, "other", c); err == nil {
		t.Fatal("wrong home")
	}
	if got, err := e.RepairPreview(ctx, "home", c); err != nil || got != digest {
		t.Fatal(got, err)
	}
	if e.Apply(ctx, "other", grant) == nil || e.Apply(ctx, "home", grant) != nil {
		t.Fatal("confirmation binding")
	}
	for _, suffix := range []string{"", "@", "@invalid", "@" + digest + "0"} {
		if _, err := ParseControl("grant-repair", c.key()+suffix); err == nil {
			t.Fatal(suffix)
		}
	}
	cancel()
	joined(t, done)
}

func TestStatusActivityCompatibility(t *testing.T) {
	id := strings.Repeat("a", 32)
	other := strings.Repeat("b", 32)
	// Call requires an exact canonical round trip, including field order.
	for _, suffix := range []string{"", `,"Active":["` + id + `"]`, `,"Verifying":["` + id + `"],"Waiting":["` + other + `"]`} {
		wire := `{"Command":"status","Enabled":1,"Projects":null,"Tasks":null,"More":false` + suffix + "}"
		var r Response
		if err := json.Unmarshal([]byte(wire), &r); err != nil || !r.valid("status") {
			t.Fatal(wire, err)
		}
		if encoded, err := json.Marshal(r); err != nil || string(encoded) != wire {
			t.Fatal(string(encoded), err)
		}
	}
	for _, sample := range []Activity{{Waiting: []string{"raw"}}, {Verifying: []string{"invalid"}}, {Active: []string{id}, Waiting: []string{id}}, {Verifying: []string{id}, Waiting: make([]string, maxRows)}} {
		if (Response{Command: "status", Activity: sample}).valid("status") {
			t.Fatal("invalid sample accepted")
		}
	}
	if (Response{Command: "tasks", Activity: Activity{Verifying: []string{id}}}).valid("tasks") {
		t.Fatal("activity outside status")
	}
}
