package cli

import (
	"crypto/rand"
	"fmt"
	"io"
	"path/filepath"
	"strconv"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/store"
)

func messageCommand() *cobra.Command {
	var stdin bool
	var receipt string
	cmd := &cobra.Command{Use: "message ISSUE [TEXT]", Short: "Queue private context for the next authorized continuation from the registered root", RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 || len(args) > 2 || stdin && receipt != "" || (len(args) == 1) != (stdin || receipt != "") {
			return registrationFailure("Use task message ISSUE TEXT, ISSUE --stdin or ISSUE --status ID.")
		}
		issue, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || issue <= 0 {
			return registrationFailure("Specify a positive issue number.")
		}
		home, err := config.Home()
		if err != nil {
			return registrationFailure("Check BATONIC_HOME.")
		}
		root, err := filepath.Abs(".")
		if err != nil {
			return registrationFailure("Check your current directory.")
		}
		root, err = filepath.EvalSymlinks(root)
		if err != nil {
			return registrationFailure("Run from the registered checkout root.")
		}
		ctx := cmd.Context()
		if receipt != "" {
			state, err := store.MessageStatus(ctx, home, root, issue, receipt)
			if err != nil {
				return registrationFailure("Receipt unavailable. Check the registered root, issue and ID before sending again.")
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), state)
			return err
		}
		target, err := store.ReadRecipient(ctx, home, root, issue)
		if err != nil {
			return registrationFailure("Run from the enabled checkout root during a live coding or review prompt. Check 'batonic status --issue N'.")
		}
		var body string
		if stdin {
			data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), store.MessageLimit+1))
			if err != nil {
				return registrationFailure("Cannot read message from stdin.")
			}
			body = string(data)
		} else {
			body = args[1]
		}
		if !store.ValidMessage(body) {
			return registrationFailure("Supply 1–4096 bytes of nonblank UTF-8 without NUL.")
		}
		id := rand.Text()
		if err := controlEndpoint.Message(ctx, home, target, id, body); err != nil {
			return registrationFailure(fmt.Sprintf("Queue not confirmed. Check 'batonic task message %d --status %s' before retrying. Verify daemon activity, version, private database permissions and remaining turns. Only one message per prompt.", issue, id))
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Queued %s for %s on project %d issue %d (task %d version %d, run %d, revision %s). Check with 'batonic task message %d --status %s'.\n", id, target.Role, target.Project, issue, target.Task, target.Version, target.Run, target.Revision, issue, id)
		return err
	}}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "Read private context from stdin instead of shell arguments")
	cmd.Flags().StringVar(&receipt, "status", "", "Look up a message receipt by ID")
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error { return registrationFailure("Check 'batonic task message --help'.") })
	return cmd
}
