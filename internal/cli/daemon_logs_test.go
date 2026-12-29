package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func segments(t *testing.T, home string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(home, "logs", "daemon-*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestDaemonLogRotation(t *testing.T) {
	home := logTestHome(t)
	dir, err := openLogs(home)
	if err != nil {
		t.Fatal(err)
	}
	logs := &daemonLogs{dir: dir, days: 7, console: diagnostics(io.Discard, slog.LevelInfo)}
	if err := logs.rotate(time.Now()); err != nil {
		t.Fatal(err)
	}
	first := logs.file.Name()
	if _, err := logs.Write(bytes.Repeat([]byte{'x'}, logLimit-1)); err != nil {
		t.Fatal(err)
	}
	if _, err := logs.Write([]byte("\n")); err != nil || logs.file.Name() != first {
		t.Fatal("premature rotation", err)
	}
	if _, err := logs.Write([]byte("{}\n")); err != nil || logs.file.Name() == first {
		t.Fatal("missing rotation", err)
	}
	if err := logs.close(); err != nil {
		t.Fatal(err)
	}
	files := segments(t, home)
	if len(files) != 2 {
		t.Fatal(files)
	}
	check, err := openLogs(home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = check.Close() }()
	for i, path := range files {
		info, err := os.Lstat(path)
		if err != nil || info.Size() != []int64{20 << 20, 3}[i] || !privateLog(check, filepath.Base(path), info) {
			t.Fatal(info, err)
		}
	}
	for range 8 {
		log, _, stop := daemonDiagnostics(home, io.Discard, slog.LevelInfo, 7)
		log.Info("daemon.started")
		stop()
	}
	if files := segments(t, home); len(files) != 6 || files[0] == first {
		t.Fatal(files)
	}
}

func TestDaemonLogAgeAndLinks(t *testing.T) {
	home := logTestHome(t)
	dir, err := openLogs(home)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	logs := &daemonLogs{dir: dir, days: 2, console: diagnostics(io.Discard, slog.LevelInfo)}
	if err := logs.rotate(now.Add(-48 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	old := logs.file.Name()
	if err := logs.rotate(now.Add(-24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	fresh := logs.file.Name()
	unrelated := filepath.Join(dir.Name(), "other.jsonl")
	if err := os.WriteFile(unrelated, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	prefix := old[:strings.LastIndex(old, "-")+1]
	hard := prefix + strings.Repeat("A", 26) + ".jsonl"
	if err := os.Link(unrelated, hard); err != nil {
		t.Fatal(err)
	}
	link := prefix + strings.Repeat("B", 26) + ".jsonl"
	if runtime.GOOS != "windows" {
		if err := os.Symlink(unrelated, link); err != nil {
			t.Fatal(err)
		}
	}
	logs.maintain(now)
	for _, path := range []string{fresh, hard, unrelated} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Fatal("expired backup retained", err)
	}
	logs.maintain(now.Add(24 * time.Hour))
	if _, err := os.Lstat(fresh); !os.IsNotExist(err) {
		t.Fatal("expired active retained", err)
	}
	if err := logs.close(); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if target, err := os.Readlink(link); err != nil || target != unrelated {
			t.Fatal(target, err)
		}
	}
	if b, err := os.ReadFile(hard); err != nil || string(b) != "untouched" {
		t.Fatal(string(b), err)
	}
}

func TestDaemonLogFallback(t *testing.T) {
	for _, kind := range []string{"file", "link", "public"} {
		t.Run(kind, func(t *testing.T) {
			home := logTestHome(t)
			path := filepath.Join(home, "logs")
			var err error
			switch kind {
			case "file":
				err = os.WriteFile(path, []byte("secret"), 0600)
			case "link":
				if runtime.GOOS == "windows" {
					t.Skip("symlink privileges")
				}
				err = os.Symlink(t.TempDir(), path)
			case "public":
				if err = os.Mkdir(path, 0755); err == nil && runtime.GOOS != "windows" {
					err = os.Chmod(path, 0755)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			log, _, stop := daemonDiagnostics(home, &stderr, slog.LevelWarn, 7)
			log.Info("daemon.started")
			log.Error("daemon.poll_failed")
			log.Error("daemon.poll_failed")
			stop()
			got := stderr.String()
			if strings.Contains(got, home) || strings.Contains(got, "secret") || strings.Contains(got, "daemon.started") || strings.Count(got, "daemon.log_failed") != 1 || strings.Count(got, "daemon.poll_failed") != 2 {
				t.Fatal(got)
			}
		})
	}
}

func TestDaemonConcurrentDiagnostics(t *testing.T) {
	home := logTestHome(t)
	var stderr bytes.Buffer
	log, _, stop := daemonDiagnostics(home, &stderr, slog.LevelDebug, 7)
	var workers sync.WaitGroup
	for i := range 16 {
		workers.Go(func() {
			child := log.With("project_id", uint64(i), "token", "secret")
			for range 50 {
				child.Debug("daemon.poll_started", "session", "secret", "run_id", "secret", slog.Group("secret", "task_id", uint64(3)))
			}
		})
	}
	workers.Wait()
	log.Debug("secret", "hint", "secret")
	stop()
	files := segments(t, home)
	if len(files) != 1 {
		t.Fatal(files)
	}
	b, err := os.ReadFile(files[0])
	if err != nil || bytes.Contains(b, []byte("secret")) || strings.Contains(stderr.String(), "secret") || strings.Count(stderr.String(), "daemon.poll_started") != 800 {
		t.Fatal("unsafe or missing output", err)
	}
	lines := bytes.Split(bytes.TrimSuffix(b, []byte("\n")), []byte("\n"))
	if len(lines) != 801 {
		t.Fatal(len(lines))
	}
	for i, line := range lines {
		var v map[string]any
		if json.Unmarshal(line, &v) != nil || v["level"] != "DEBUG" || i < 800 && (v["event"] != "daemon.poll_started" || v["project_id"] == nil) {
			t.Fatal(string(line))
		}
	}
}

func TestDaemonLogWriteFailure(t *testing.T) {
	var stderr bytes.Buffer
	dir, err := openLogs(logTestHome(t))
	if err != nil {
		t.Fatal(err)
	}
	logs := &daemonLogs{dir: dir, days: 7, console: diagnostics(&stderr, slog.LevelInfo)}
	if err := logs.rotate(time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := logs.file.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := logs.Write([]byte("{}\n")); err == nil {
			t.Fatal("expected write failure")
		}
	}
	if strings.Count(stderr.String(), "daemon.log_failed") != 1 || strings.Contains(stderr.String(), dir.Name()) {
		t.Fatal(stderr.String())
	}
}

func TestDaemonQuietRestart(t *testing.T) {
	home := logTestHome(t)
	dir, err := openLogs(home)
	if err != nil {
		t.Fatal(err)
	}
	logs := &daemonLogs{dir: dir, days: 7, console: diagnostics(io.Discard, slog.LevelInfo)}
	if err := logs.rotate(time.Now().Add(-72 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	old := logs.file.Name()
	if err := logs.close(); err != nil {
		t.Fatal(err)
	}

	// A shorter retention must take effect before the first enabled record.
	var stderr bytes.Buffer
	log, _, stop := daemonDiagnostics(home, &stderr, slog.LevelError, 2)
	log.Info("daemon.started")
	log.Warn("daemon.task_blocked")
	stop()
	files := segments(t, home)
	if len(files) != 1 || files[0] == old || stderr.Len() != 0 {
		t.Fatal(files, stderr.String())
	}
	if b, err := os.ReadFile(files[0]); err != nil || len(b) != 0 {
		t.Fatal(string(b), err)
	}
}

// macOS commonly places temporary directories below the /var symlink.
// Resolve only test fixtures. Production rejects every linked component.
func logTestHome(t *testing.T) string {
	t.Helper()
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDaemonLogAncestorLink(t *testing.T) {
	base := logTestHome(t)
	target := filepath.Join(base, "target", "home")
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(filepath.Dir(target), alias); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlink privileges")
		}
		t.Fatal(err)
	}
	redirected := filepath.Join(alias, "home")
	check := func() {
		t.Helper()
		var stderr bytes.Buffer
		log, _, stop := daemonDiagnostics(redirected, &stderr, slog.LevelDebug, 1)
		log.Info("daemon.started")
		log.Error("daemon.poll_failed")
		stop()
		got := stderr.String()
		if strings.Count(got, "daemon.log_failed") != 1 || !strings.Contains(got, "daemon.started") || !strings.Contains(got, "daemon.poll_failed") || strings.Contains(got, base) {
			t.Fatal(got)
		}
	}
	check()
	if _, err := os.Lstat(filepath.Join(target, "logs")); !os.IsNotExist(err) {
		t.Fatal("redirected creation", err)
	}
	dir, err := openLogs(target)
	if err != nil {
		t.Fatal(err)
	}
	logs := &daemonLogs{dir: dir, days: 1}
	if err := logs.rotate(time.Now().Add(-48 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	old := logs.file.Name()
	if err := logs.close(); err != nil {
		t.Fatal(err)
	}
	check()
	if files := segments(t, target); len(files) != 1 || files[0] != old {
		t.Fatal("redirected retention", files)
	}
}

func TestDaemonLogPinnedDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("open directory handles can prevent renames")
	}
	base := logTestHome(t)
	parent := filepath.Join(base, "parent")
	home := filepath.Join(parent, "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := openLogs(home)
	if err != nil {
		t.Fatal(err)
	}
	logs := &daemonLogs{dir: dir, days: 1}
	defer func() { _ = logs.close() }()
	if err := logs.rotate(time.Now().Add(-48 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(base, "moved")
	if err := os.Rename(parent, moved); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "other")
	redirected := filepath.Join(other, "home", "logs")
	if err := os.MkdirAll(redirected, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(redirected, filepath.Base(logs.file.Name()))
	if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, parent); err != nil {
		t.Fatal(err)
	}
	if err := logs.rotate(time.Now()); err != nil {
		t.Fatal(err)
	}
	if files := segments(t, filepath.Join(moved, "home")); len(files) != 1 || filepath.Base(files[0]) != filepath.Base(logs.file.Name()) {
		t.Fatal(files)
	}
	if files := segments(t, home); len(files) != 1 || filepath.Base(files[0]) != filepath.Base(sentinel) {
		t.Fatal(files)
	}
}

func TestReloadDiagnostics(t *testing.T) {
	home := logTestHome(t)
	dir, err := openLogs(home)
	if err != nil {
		t.Fatal(err)
	}
	old := &daemonLogs{dir: dir, days: 7, console: diagnostics(io.Discard, slog.LevelInfo)}
	if old.rotate(time.Now().Add(-72*time.Hour)) != nil || old.close() != nil {
		t.Fatal("seed log")
	}
	var stderr bytes.Buffer
	log, apply, stop := daemonDiagnostics(home, &stderr, slog.LevelError, 7)
	defer stop()
	if len(segments(t, home)) != 2 {
		t.Fatal("early expiry")
	}
	apply(slog.LevelDebug, 2)
	log.Debug("daemon.poll_started", "secret", "hidden")
	files := segments(t, home)
	if len(files) != 1 {
		t.Fatal("retention not applied")
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, output := range []string{stderr.String(), string(data)} {
		if strings.Contains(output, "hidden") || !strings.Contains(output, "daemon.poll_started") {
			t.Fatal("unsafe or missing debug record")
		}
	}
}
