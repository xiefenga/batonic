package cli

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/daemon"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

// Tests substitute a private cross-process lock before running commands.
var acquirePollingLock = daemon.Acquire
var controlEndpoint ipc.Endpoint

func withPollingStore(cmd *cobra.Command, run func(*store.Store, string) error) error {
	f, err := acquirePollingLock()
	if err != nil {
		return registrationFailure("Stop the foreground daemon or poll first, and check account lock permissions.")
	}
	defer func() { _ = f.Close() }()
	ctx := cmd.Context()
	home, err := config.Home()
	if err != nil {
		return registrationFailure("Set BATONIC_HOME to an absolute directory.")
	}
	db, err := store.Open(ctx, home)
	if err != nil {
		return registrationFailure("Check the Batonic home and database version.")
	}
	defer func() { _ = db.Close() }()
	if cmd.Name() == "daemon" || cmd.Name() == "poll" {
		if err := db.RecoverOwners(ctx, agent.TreeEmpty); err != nil {
			return registrationFailure("Cannot verify interrupted runs. Check the local database before polling.")
		}
	}
	return run(db, home)
}

func daemonCommand() *cobra.Command {
	var supervised bool
	cmd := &cobra.Command{Use: "daemon", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		started := false
		err := withPollingStore(cmd, func(db *store.Store, home string) error {
			ctx := cmd.Context()
			if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Check target protections separately. Human-only merging is unverified. GitLab HTTP exposes tokens and code in cleartext."); err != nil {
				return err
			}
			cfg, err := config.Load(home, 0)
			if err != nil {
				return registrationFailure("Check global settings in config.yaml.")
			}
			level, days := logSettings(cfg)
			log, update, closeLog := daemonDiagnostics(home, cmd.ErrOrStderr(), level, days)
			defer closeLog()
			logging := func(next config.Settings) { update(logSettings(next)) }
			unclean, err := db.StartDaemon(ctx, supervised)
			if err != nil {
				return registrationFailure("Supervised startup blocked. Inspect recent daemon exits and database access.")
			}
			if unclean {
				log.Warn("daemon.previous_shutdown_unrecorded")
			}
			started = true
			if err := daemon.Serve(ctx, db, home, cfg, log, controlEndpoint, logging, preparePoll); err != nil && ctx.Err() == nil {
				log.Error("daemon.start_failed")
				return registrationFailure("Check the local control endpoint, global settings and registrations. Enable at least one trusted project with 'batonic project enable <path>'.")
			}
			finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if db.StopDaemon(finish) != nil {
				return registrationFailure("Cannot record daemon shutdown.")
			}
			return nil
		})
		if supervised && !started && err != nil {
			_, writeErr := fmt.Fprintln(cmd.ErrOrStderr(), "Supervised startup blocked. Check the polling lock, state, settings and recent exits before restarting.")
			return writeErr
		}
		return err
	}}
	cmd.Flags().BoolVar(&supervised, "supervised", false, "Use bounded restarts under a per-user service manager")
	for _, action := range []string{"status", "projects", "tasks", "reload", "stop"} {
		cmd.AddCommand(controlCommand(action))
	}
	cmd.SetHelpTemplate("Usage:\n  batonic daemon [--supervised | status|projects|tasks|reload|stop]\n\nPoll enabled projects in the foreground. Press Ctrl+C to stop.\n")
	return cmd
}

func enableCommand(enabled bool) *cobra.Command {
	action := "disable"
	if enabled {
		action = "enable"
	}
	cmd := &cobra.Command{Use: action + " <path>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return withPollingStore(cmd, func(db *store.Store, home string) error {
			ctx := cmd.Context()
			root, _, err := checkoutRoot(ctx, args[0])
			if err != nil {
				return err
			}
			if err := db.SetEnabled(ctx, root, enabled); err != nil {
				return registrationFailure("Specify a trusted registered checkout and check database permissions.")
			}
			if !enabled {
				for _, message := range daemon.DisableWithdrawals(ctx, db, home, root) {
					if _, err = fmt.Fprintln(cmd.OutOrStdout(), message); err != nil {
						return err
					}
				}
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Daemon polling "+action+"d.")
			return err
		})
	}}
	cmd.SetHelpTemplate("Usage:\n  batonic project " + action + " <path>\n\nStop polling before changing a trusted registered project.\n")
	return cmd
}

func controlCommand(action string) *cobra.Command {
	cmd := &cobra.Command{Use: action, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if action == "reload" {
			home, err := config.Home()
			if err != nil {
				return registrationFailure("Set BATONIC_HOME to the running daemon home.")
			}
			applied, err := controlEndpoint.Reload(cmd.Context(), home)
			if err != nil {
				return registrationFailure("Reload unconfirmed. Check the live daemon, account and BATONIC_HOME.")
			}
			if !applied {
				return registrationFailure("Reload rejected. Previous settings retained. Check global and enabled project YAML, prompt templates and registrations.")
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Live daemon settings reloaded. New limits apply at admission. Existing sessions stay pinned.")
			return err
		}
		r, err := controlEndpoint.Call(cmd.Context(), action)
		if err != nil {
			return registrationFailure("No verified live daemon reply. Check the foreground process and local endpoint. Use 'batonic status' for a local snapshot.")
		}
		var out strings.Builder
		switch action {
		case "status":
			fmt.Fprintf(&out, "Live daemon running. %d enabled projects at startup.\n", r.Enabled)
		case "stop":
			out.WriteString("Live daemon stopping. Wait for the foreground process to exit.\n")
		case "projects":
			out.WriteString("Live daemon projects\n")
			for _, p := range r.Projects {
				platform := "GitHub"
				if p.GitLab {
					platform = "GitLab"
				}
				fmt.Fprintf(&out, "Project %d  %s  enabled=%t\n", p.ID, platform, p.Enabled)
			}
		case "tasks":
			out.WriteString("Live daemon task records\n")
			for _, t := range r.Tasks {
				fmt.Fprintf(&out, "Task %d  project %d  issue #%d  %s  paused=%t  cancelled=%t  key %d.%d.%d.%d\n", t.ID, t.ProjectID, t.Issue, t.Phase, t.Paused, t.Cancelled, t.ProjectID, t.Issue, t.ID, t.Version)
			}
		}
		if r.More {
			out.WriteString("Additional records omitted.\n")
		}
		_, err = fmt.Fprint(cmd.OutOrStdout(), out.String())
		return err
	}}
	cmd.SetHelpTemplate("Usage:\n  batonic daemon " + action + "\n")
	return cmd
}

// The config loader validates both values before publication.
func logSettings(cfg config.Settings) (slog.Level, int) {
	var level slog.Level
	_ = level.UnmarshalText([]byte(cfg.Logging.Level))
	days, _ := strconv.Atoi(strings.TrimSuffix(cfg.Logging.Retention, "d"))
	return level, days
}
