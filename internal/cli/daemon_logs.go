package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"
)

// Both handlers share the same field allowlist. File failures are reported
// through the text handler alone, including when slog discards a write error.
type daemonHandler struct {
	slog.Handler
	file slog.Handler
}

func (h daemonHandler) Handle(ctx context.Context, r slog.Record) error {
	return errors.Join(h.Handler.Handle(ctx, r), h.file.Handle(ctx, r))
}

func (h daemonHandler) WithAttrs(a []slog.Attr) slog.Handler {
	return daemonHandler{h.Handler.WithAttrs(slices.Clone(a)), h.file.WithAttrs(a)}
}

func (h daemonHandler) WithGroup(name string) slog.Handler {
	return daemonHandler{h.Handler.WithGroup(name), h.file.WithGroup(name)}
}

func daemonDiagnostics(home string, stderr io.Writer, level slog.Level, days int) (*slog.Logger, func()) {
	console := diagnostics(stderr, level)
	logs := &daemonLogs{console: console, days: days}
	dir, err := openLogs(home)
	if err != nil {
		console.Error("daemon.log_failed")
		return console, func() {}
	}
	logs.dir = dir
	if err := logs.rotate(time.Now()); err != nil {
		logs.disable()
		return console, func() {}
	}
	// Retention also applies to quiet daemons with no enabled log events.
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Hour)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-tick.C:
				logs.maintain(now)
			}
		}
	}()
	return slog.New(daemonHandler{console.Handler(), slog.NewJSONHandler(logs, diagnosticOptions(level))}), func() {
		close(stop)
		<-done
		if logs.dir != nil && logs.close() != nil {
			console.Error("daemon.log_failed")
		}
	}
}

func openLogs(home string) (*os.Root, error) {
	base, err := os.Lstat(home)
	if err != nil || !base.IsDir() {
		return nil, os.ErrPermission
	}
	path := filepath.Join(home, "logs")
	if err := makeLogDir(path); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || !privateLog(path, info) {
		return nil, os.ErrPermission
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	actual, err := dir.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		_ = dir.Close()
		return nil, os.ErrPermission
	}
	return dir, nil
}

const logLimit = 20 << 20
const logStamp = "20060102T150405.000000000Z"

var logName = regexp.MustCompile(`^daemon-([0-9]{8}T[0-9]{6}\.[0-9]{9}Z)-[A-Z2-7]{26}\.jsonl$`)

type daemonLogs struct {
	mu      sync.Mutex
	console *slog.Logger
	dir     *os.Root
	days    int
	file    *os.File
	size    int
	started time.Time
}

func (l *daemonLogs) close() error {
	var err error
	if l.file != nil {
		err = l.file.Close()
	}
	err = errors.Join(err, l.dir.Close())
	l.dir = nil
	return err
}

func (l *daemonLogs) disable() {
	_ = l.close()
	l.console.Error("daemon.log_failed")
}

func (l *daemonLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.dir == nil {
		return 0, os.ErrClosed
	}
	now := time.Now()
	if len(p) > logLimit {
		l.disable()
		return 0, io.ErrShortWrite
	}
	if len(p) > logLimit-l.size || l.expired(now, l.started) {
		if err := l.rotate(now); err != nil {
			l.disable()
			return 0, err
		}
	}
	n, err := l.file.Write(p)
	l.size += n
	if err != nil {
		l.disable()
	}
	return n, err
}

func (l *daemonLogs) expired(now, started time.Time) bool {
	return int(now.Sub(started)/(24*time.Hour)) >= l.days
}

func (l *daemonLogs) maintain(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.dir == nil {
		return
	}
	if l.expired(now, l.started) {
		if l.rotate(now) != nil {
			l.disable()
		}
	} else if l.prune(now) != nil {
		l.disable()
	}
}

// The account lock serializes daemon instances. Create a fresh segment
// exclusively on each start and rotation, never rename over an existing path.
func (l *daemonLogs) rotate(now time.Time) error {
	if l.file != nil {
		err := l.file.Close()
		l.file = nil
		if err != nil {
			return err
		}
	}
	if err := l.prune(now); err != nil {
		return err
	}
	name := "daemon-" + now.UTC().Format(logStamp) + "-" + rand.Text() + ".jsonl"
	f, err := l.dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !privateLog(f.Name(), info) {
		_ = f.Close()
		return os.ErrPermission
	}
	l.file, l.size, l.started = f, 0, now
	return nil
}

func (l *daemonLogs) prune(now time.Time) error {
	entries, err := fs.ReadDir(l.dir.FS(), ".")
	if err != nil {
		return err
	}
	kept := 0
	// ReadDir sorts names, so timestamps descend in reverse order.
	for _, entry := range slices.Backward(entries) {
		name := entry.Name()
		match := logName.FindStringSubmatch(name)
		if match == nil || l.file != nil && name == filepath.Base(l.file.Name()) {
			continue
		}
		stamp, err := time.Parse(logStamp, match[1])
		if err != nil {
			continue
		}
		info, err := l.dir.Lstat(name)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || !privateLog(filepath.Join(l.dir.Name(), name), info) {
			continue
		}
		if kept < 5 && !l.expired(now, stamp) {
			kept++
			continue
		}
		if err := l.dir.Remove(name); err != nil {
			return err
		}
	}
	return nil
}
