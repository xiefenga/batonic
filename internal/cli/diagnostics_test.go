package cli

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestDiagnosticLevels(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug, slog.LevelWarn, slog.LevelError} {
		t.Run(level.String(), func(t *testing.T) {
			var buf bytes.Buffer
			log := diagnostics(&buf, level)
			log.Debug("cli.execute", slog.Uint64("project_id", 12), slog.Uint64("task_id", 34), slog.Uint64("run_id", 56))
			if level > slog.LevelDebug {
				if buf.Len() != 0 {
					t.Fatalf("unexpected DEBUG record %q", buf.String())
				}
				return
			}
			for _, field := range []string{"level=DEBUG", "event=cli.execute", "project_id=12", "task_id=34", "run_id=56"} {
				if !strings.Contains(buf.String(), field) {
					t.Errorf("missing %q in %q", field, buf.String())
				}
			}
		})
	}
}

func TestSensitiveDiagnostics(t *testing.T) {
	for _, value := range []string{"synthetic-token", "https://user:secret@example.org", "private prompt", "agent response", "job output", "issue body"} {
		var out, stderr bytes.Buffer
		log := diagnostics(&stderr, slog.LevelDebug)
		if err := execute(t.Context(), []string{value}, "dev", &out, &stderr, log); err == nil {
			t.Fatal("expected invalid arguments")
		}
		log.Warn("daemon.previous_shutdown_unrecorded", "process", value)
		log.Debug(value, "token", value, "url", value, "payload", value, "task_id", value, "hint", value, slog.Group(value, "run_id", uint64(1)))
		if out.Len() != 0 || strings.Contains(stderr.String(), value) {
			t.Fatalf("unsafe output stdout=%q stderr=%q", out.String(), stderr.String())
		}
		for _, event := range []string{"event=daemon.previous_shutdown_unrecorded", "event=cli.execute", "event=cli.invalid_arguments"} {
			if !strings.Contains(stderr.String(), event) {
				t.Errorf("missing %q in %q", event, stderr.String())
			}
		}
	}
}

type failedOutput struct{}

func (failedOutput) Write([]byte) (int, error) {
	return 0, errors.New("synthetic-secret")
}

func TestOutputFailure(t *testing.T) {
	var stderr bytes.Buffer
	err := Execute(t.Context(), []string{"version"}, "dev", failedOutput{}, &stderr)
	if err == nil || !strings.Contains(stderr.String(), "event=cli.output_failed") || strings.Contains(stderr.String(), "synthetic-secret") {
		t.Fatalf("err=%v stderr=%q", err, stderr.String())
	}
}
