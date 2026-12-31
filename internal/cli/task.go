package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/daemon"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func taskCommand() *cobra.Command {
	root := &cobra.Command{Use: "task", Short: "Control a task using its current status key", RunE: func(*cobra.Command, []string) error { return errInvalidArguments }}
	root.AddCommand(messageCommand(), mergeCommand())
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
					r, err := controlEndpoint.Retry(cmd.Context(), home, c)
					if errors.Is(err, ipc.ErrRefused) {
						return registrationFailure("Retry refused. Refresh 'batonic status --issue N'. Check project enablement, pause, authorization, settings and confirmed process exit. Cancelled tasks, uncertain writes and completed missing reviews cannot be retried online.")
					}
					if err != nil {
						return registrationFailure("Retry not confirmed. Check the running daemon and 'batonic status --issue N' before replaying the same key.")
					}
					outcome := "accepted"
					if r.Queued {
						outcome = "already queued"
					}
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", r.Step, outcome)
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
			cmd.SetHelpTemplate("Usage:\n  batonic task retry PROJECT.ISSUE.TASK.VERSION [--live]\n\nQueue safe recovery through the running daemon. Copy the current key from batonic status --issue N.\n")
		}
		root.AddCommand(cmd)
	}
	return root
}
