package cli

import (
	"io"
	"log/slog"
)

// Only fixed event names and numeric IDs may cross the diagnostic boundary.
// In particular, never format an argument or a returned error as the message.
func diagnostics(w io.Writer, level slog.Leveler) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, diagnosticOptions(level)))
}

func diagnosticOptions(level slog.Leveler) *slog.HandlerOptions {
	return &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) != 0 {
				return slog.Attr{}
			}
			switch a.Key {
			case slog.TimeKey:
				if a.Value.Kind() == slog.KindTime {
					return a
				}
			case slog.LevelKey:
				if _, ok := a.Value.Any().(slog.Level); ok {
					return a
				}
			case slog.MessageKey:
				switch a.Value.String() {
				case "daemon.previous_shutdown_unrecorded", "daemon.reloaded", "daemon.reload_failed", "daemon.start_failed", "daemon.started", "daemon.stopped", "daemon.poll_started", "daemon.log_failed",
					"daemon.merge_reconciliation_failed", "daemon.poll_failed", "daemon.task_blocked", "daemon.gitlab_http", "cli.execute", "cli.output_failed", "cli.invalid_arguments":
					return slog.String("event", a.Value.String())
				}
			case "hint":
				if a.Value.String() == usageHint {
					return slog.String("hint", usageHint)
				}
			case "project_id", "task_id", "run_id":
				if a.Value.Kind() == slog.KindUint64 {
					return a
				}
			}
			return slog.Attr{}
		},
	}
}

const usageHint = "Invalid arguments. Run 'batonic help' for usage."
