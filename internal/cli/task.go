package cli

import (
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/daemon"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func taskCommand() *cobra.Command {
	root := &cobra.Command{Use: "task", Short: "Control a task using its current status key", RunE: func(*cobra.Command, []string) error { return errInvalidArguments }}
	root.AddCommand(messageCommand())
	for _, action := range []string{"pause", "resume", "cancel", "retry", "grant-repair"} {
		var live bool
		cmd := &cobra.Command{Use: action + " PROJECT.ISSUE.TASK.VERSION", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			c, err := ipc.ParseControl(action, args[0])
			if err != nil {
				return registrationFailure("Copy the exact control key from 'batonic status --issue N'.")
			}
			if action == "grant-repair" {
				yes, e := confirmGrant(cmd, c)
				if e != nil || !yes {
					return e
				}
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

func grantSummary(g store.GrantStatus) string {
	if g.Grants == 0 {
		return ""
	}
	retired := g.Grants - g.GrantsUsed
	pending := ""
	if g.GrantPending {
		retired--
		pending = ", 1 pending"
	}
	return fmt.Sprintf("  repair grants %d (%d used, %d retired%s)", g.Grants, g.GrantsUsed, retired, pending)
}

func confirmGrant(cmd *cobra.Command, c ipc.Control) (bool, error) {
	term, ok := statusTerminal(cmd.InOrStdin(), cmd.OutOrStdout(), false)
	if !ok {
		return false, registrationFailure("Use an interactive terminal to confirm a repair grant.")
	}
	home, err := config.Home()
	if err != nil {
		return false, registrationFailure("Check BATONIC_HOME.")
	}
	data, err := store.ReadDashboard(cmd.Context(), home, c.Issue)
	if err != nil {
		return false, registrationFailure("Check local task status.")
	}
	snapshot := update{data: data, online: true, controls: true, at: time.Now()}
	for _, t := range data.Tasks {
		for _, a := range snapshot.controlsFor(t) {
			if a.control == c {
				if err = term.write(a.prompt() + "\nPress y to grant one repair, Esc to decline.\n"); err != nil {
					return false, err
				}
				restore, err := term.enter()
				if err != nil {
					return false, err
				}
				for {
					k, e := term.readGrant(200)
					if k != 0 || e != nil || cmd.Context().Err() != nil {
						return k == 'y', errors.Join(e, cmd.Context().Err(), restore())
					}
				}
			}
		}
	}
	return false, registrationFailure("No verified repair grant available for this key. Check status after polling.")
}
