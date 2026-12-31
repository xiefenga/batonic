package cli

import (
	"fmt"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/daemon"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func taskCommand() *cobra.Command {
	root := &cobra.Command{Use: "task", Short: "Control a task using its current status key", RunE: func(*cobra.Command, []string) error { return errInvalidArguments }}
	for _, action := range []string{"pause", "resume", "cancel", "retry"} {
		var live bool
		cmd := &cobra.Command{Use: action + " PROJECT.ISSUE.TASK.VERSION", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			c, err := ipc.ParseControl(action, args[0])
			if err != nil {
				return registrationFailure("Copy the exact control key from 'batonic status --issue N'.")
			}
			if live || action == "retry" {
				home, e := config.Home()
				if e != nil {
					return registrationFailure("Check BATONIC_HOME.")
				}
				if action == "retry" {
					r, e := controlEndpoint.Retry(cmd.Context(), home, c)
					if e != nil {
						return registrationFailure("Retry not confirmed. Check the running daemon and 'batonic status --issue N' before resending the same key.")
					}
					if r.Step == "" {
						return retryRefusal(r.Outcome, c.Issue)
					}
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "Task %d: %s %s. Check status for the result.\n", c.Issue, r.Step, r.Outcome)
					return err
				}
				err = controlEndpoint.Apply(cmd.Context(), home, c)
			} else {
				err = withPollingStore(cmd, func(db *store.Store, home string) error {
					return daemon.Control(cmd.Context(), db, home, c, preparePoll)
				})
			}
			if err != nil {
				return registrationFailure("Control not confirmed. Check 'batonic status --issue N' before retrying. Use --live with the daemon. Resume requires an enabled project and current authorization, revision and sessions. Safety blocks require manual recovery.")
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Task control recorded. Check status for shutdown and any remaining blocks.")
			return err
		}}
		cmd.Flags().BoolVar(&live, "live", false, "Send to the running foreground daemon")
		cmd.SetHelpTemplate("Usage:\n  batonic task " + action + " PROJECT.ISSUE.TASK.VERSION [--live]\n\nCopy the key from batonic status --issue N. Cancellation is permanent.\n")
		if action == "retry" {
			cmd.Short = "Queue safe recovery through the running daemon"
			cmd.SetHelpTemplate("Usage:\n  batonic task retry PROJECT.ISSUE.TASK.VERSION [--live]\n\nRequires the running daemon. Copy the key from batonic status --issue N.\n")
		}
		root.AddCommand(cmd)
	}
	return root
}

func retryRefusal(reason string, issue int64) error {
	hint := map[string]string{
		"paused":         "Clear the pause with 'batonic task resume' and refresh the key.",
		"cancelled":      "Cancellation is permanent.",
		"disabled":       "Enable the project for daemon polling first.",
		"busy":           "Wait for the current operation to finish and refresh the key.",
		"configuration":  "Check the registered checkout, credentials and loaded settings.",
		"review missing": "Inspect the native verdict. Guarded continuation is unavailable.",
		"unsupported":    "Inspect the block and run history before manual recovery.",
		"stale":          "Copy the latest control key.",
	}
	return registrationFailure(fmt.Sprintf("Retry refused (%s). %s Check 'batonic status --once --issue %d'.", reason, hint[reason], issue))
}
