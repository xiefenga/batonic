package cli

import (
	"context"
	"flag"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

type failureNotice chan string

func (n failureNotice) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "daemon.poll_failed") {
		select {
		case n <- string(p):
		default:
		}
	}
	return len(p), nil
}

func TestDaemonCommands(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	home := logTestHome(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("BATONIC_HOME", home)
	dir := testCheckout(t)
	run := func(ok bool, args ...string) {
		t.Helper()
		var diag strings.Builder
		err := Execute(t.Context(), args, "test", io.Discard, &diag)
		if (err == nil) != ok {
			t.Fatalf("%v: %v %s", args, err, diag.String())
		}
	}
	run(true, "daemon", "--help")
	run(false, "daemon", "status")
	run(false, "daemon", "stop", "extra")
	run(false, "daemon", "extra")
	run(false, "project", "enable")
	run(false, "project", "enable", dir)
	root, _, err := checkoutRoot(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// Deliberately mismatched origin keeps this test entirely offline.
	p := offlineProject(root)
	if _, err = db.Register(ctx, p); err != nil {
		t.Fatal(err)
	}
	run(false, "daemon")
	run(true, "project", "enable", dir)
	if _, _, err := db.Claim(ctx, 1, 42); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.Claim(ctx, 1, 43); err != nil {
		t.Fatal(err)
	}
	run(false, "task", "pause", "1.42.1.01")
	run(true, "task", "pause", "1.42.1.1")
	run(false, "task", "resume", "1.42.1.2")
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("logging:\n  level: debug\n  retention: 2d\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout strings.Builder
	notice := make(failureNotice, 1)
	done := make(chan error, 1)
	go func() { done <- Execute(ctx, []string{"daemon"}, "test", &stdout, notice) }()
	defer func() {
		if t.Failed() {
			cancel()
		}
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("shutdown stalled")
		}
		files := segments(t, home)
		if len(files) != 2 || stdout.Len() != 0 {
			t.Fatalf("unexpected files or stdout: %v %q", files, stdout.String())
		}
		if b, err := os.ReadFile(files[0]); err != nil || !strings.Contains(string(b), "daemon.start_failed") {
			t.Error("missing startup failure", err)
		}
		b, err := os.ReadFile(files[1])
		if err != nil || strings.Contains(string(b), root) || strings.Contains(string(b), "private-secret") {
			t.Fatal("unsafe or missing daemon log", err)
		}
		for _, event := range []string{"daemon.started", "daemon.poll_started", "daemon.poll_failed", "daemon.reload_failed", "daemon.reloaded", "daemon.stopped"} {
			if !strings.Contains(string(b), event) {
				t.Errorf("missing %s", event)
			}
		}
		run(false, "daemon", "status")
		run(true, "project", "disable", dir)
		run(false, "daemon")
	}()
	select {
	case msg := <-notice:
		if strings.Contains(msg, root) || !strings.Contains(msg, "project_id=1") {
			t.Fatal(msg)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no project diagnostic")
	}
	run(false, "daemon")
	run(false, "project", "disable", dir)
	run(false, "project", "enable", dir)
	run(false, "project", "poll", dir)
	run(true, "status")
	for action, want := range map[string]string{"status": "1 enabled", "projects": "Project 1  GitHub  enabled=true", "tasks": "Task 1  project 1  issue #42  Pending"} {
		var out strings.Builder
		if err := Execute(ctx, []string{"daemon", action}, "test", &out, io.Discard); err != nil || !strings.Contains(out.String(), "Live daemon") || !strings.Contains(out.String(), want) || strings.Contains(out.String(), root) {
			t.Fatalf("%s: %v %s", action, err, out.String())
		}
	}
	run(true, "task", "pause", "43", "--project", dir)
	if task, err := db.Task(ctx, 1, 43); err != nil || !task.Paused {
		t.Fatal("automatic live pause failed", err)
	}
	run(false, "task", "cancel", "1.42.1.2")
	run(false, "task", "cancel", "1.42.1.1", "--live")
	run(true, "task", "cancel", "1.42.1.2", "--live")
	run(false, "task", "resume", "1.42.1.3", "--live")
	// Keep the database fixed but change both possible user home variables.
	for _, args := range [][]string{{"project", "poll", dir}, {"daemon"}} {
		other := t.TempDir()
		child := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestPollingContender$", "--", "polling-contender"}, args...)...)
		child.Env = append(os.Environ(), "HOME="+other, "USERPROFILE="+other, "TMPDIR="+other, "TEMP="+other, "TMP="+other)
		if output, err := child.CombinedOutput(); err != nil {
			t.Errorf("%s contender: %v: %s", args[0], err, output)
		}
	}
	if paths, err := db.Enabled(ctx); err != nil || paths[1] != root {
		t.Fatal(paths, err)
	}
	if ok, err := controlEndpoint.Reload(ctx, t.TempDir()); err == nil || ok {
		t.Fatal("wrong home accepted")
	}
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("logging: {level: private-secret}"), 0600); err != nil {
		t.Fatal(err)
	}
	var diag strings.Builder
	if err := Execute(ctx, []string{"daemon", "reload"}, "test", io.Discard, &diag); err == nil || !strings.Contains(diag.String(), "rejected") || strings.Contains(diag.String(), "private-secret") {
		t.Fatal(diag.String())
	}
	run(true, "daemon", "status")
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("scheduler: {max_concurrent_runs: 1}"), 0600); err != nil {
		t.Fatal(err)
	}
	run(true, "daemon", "reload")
	run(true, "daemon", "stop")
}

// TestPollingContender runs in a separate process while the parent daemon
// holds the isolated lock. Require rejection before any checkout validation.
func TestPollingContender(t *testing.T) {
	if flag.Arg(0) != "polling-contender" {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var diag strings.Builder
	err := Execute(ctx, flag.Args()[1:], "test", io.Discard, &diag)
	if err == nil || !strings.Contains(diag.String(), "Stop the foreground daemon or poll first") {
		t.Fatalf("expected lock contention, got %v (%s)", err, diag.String())
	}
}

// All CLI tests use a temporary namespace, including the contender process.
// Atomic directory creation models exclusion without touching a running daemon.
func TestMain(m *testing.M) {
	controlEndpoint = ipc.Isolated(rand.Uint64())
	acquirePollingLock = func() (io.Closer, error) {
		home := os.Getenv("BATONIC_HOME")
		if home == "" {
			return nil, os.ErrInvalid
		}
		lock := testLock(filepath.Join(home, "test-poll.lock"))
		return lock, os.Mkdir(string(lock), 0700)
	}
	m.Run()
}

type testLock string

func (l testLock) Close() error { return os.Remove(string(l)) }

func offlineProject(root string) store.Project {
	return store.Project{Path: root, Host: "github.com", Repository: "alex/other", RepositoryID: 1, OwnerID: 2, OwnerLogin: "alex", AuthorName: "Alex Tester", AuthorEmail: "alex@example.test",
		Coder:    store.App{AppID: 3, BotID: 4, InstallationID: 5, Slug: "coder", BotLogin: "coder[bot]", KeyRef: "github.com/2/3/Coder"},
		Reviewer: store.App{AppID: 6, BotID: 7, InstallationID: 8, Slug: "reviewer", BotLogin: "reviewer[bot]", KeyRef: "github.com/2/6/Reviewer"}}
}

func TestTaskRetryCommand(t *testing.T) {
	home := logTestHome(t)
	t.Setenv("BATONIC_HOME", home)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server, err := controlEndpoint.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dir := testCheckout(t)
	path, _, err := checkoutRoot(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	id, err := db.Register(ctx, offlineProject(path))
	if err != nil {
		t.Fatal(err)
	}
	if err = db.SetEnabled(ctx, path, true); err != nil {
		t.Fatal(err)
	}
	task, _, err := db.Claim(ctx, id, 148)
	if err != nil {
		t.Fatal(err)
	}
	key := ipc.Control{Action: "retry", Project: id, Task: task.ID, Issue: 148, Version: task.Version}
	lock, err := acquirePollingLock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	server.SetRetryCheck(home, func(_ context.Context, c ipc.Control) bool { return c == key })
	server.SetRetry(home, func(_ context.Context, c ipc.Control) (ipc.RetryResult, error) {
		if c == key {
			return ipc.RetryResult{Step: "check"}, nil
		}
		if c.Version != 4 {
			return ipc.RetryResult{}, store.ErrStale
		}
		return ipc.RetryResult{Step: "retry-coding", Queued: true}, nil
	})
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, cancel, nil, 1) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	if controlEndpoint.CanRetry(ctx, home+"-other", key) {
		t.Fatal("wrong home accepted")
	}
	for action, want := range map[string]string{"show": "Controls: open, retry", "retry": "check accepted"} {
		var out strings.Builder
		if err := Execute(ctx, []string{"task", action, "148", "--project", dir}, "test", &out, io.Discard); err != nil || !strings.Contains(out.String(), want) {
			t.Fatal(action, err, out.String())
		}
	}
	for _, args := range [][]string{{"1.2.3.4"}, {"1.2.3.4", "--live"}, {"1.2.3.04"}, {"1.2.3.5"}} {
		var out, diag strings.Builder
		err := Execute(ctx, append([]string{"task", "retry"}, args...), "test", &out, &diag)
		if args[0] == "1.2.3.4" {
			if err != nil || out.String() != "retry-coding already queued\n" {
				t.Fatal(err, out.String(), diag.String())
			}
		} else if err == nil || out.Len() != 0 {
			t.Fatal(args, out.String())
		}
	}
}
