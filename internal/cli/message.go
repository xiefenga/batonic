package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"strconv"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func messageCommand() *cobra.Command {
	var stdin bool
	var receipt, project string
	cmd := &cobra.Command{Use: "message ISSUE [TEXT]", Short: "Queue private context for the current run in a registered checkout", RunE: func(cmd *cobra.Command, args []string) error {
		home, err := config.Home()
		if err != nil {
			return registrationFailure("Check BATONIC_HOME.")
		}
		ctx := cmd.Context()
		if receipt != "" && len(args) == 0 && !stdin {
			state, err := store.MessageState(ctx, home, receipt)
			if err != nil {
				return registrationFailure("Receipt unavailable. Check the ID and Batonic home before sending anything again.")
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), state)
			return err
		}
		if receipt != "" || stdin && len(args) != 1 || !stdin && len(args) != 2 {
			return registrationFailure("Use task message ISSUE TEXT, task message ISSUE --stdin or task message --status ID.")
		}
		issue, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || issue <= 0 || strconv.FormatInt(issue, 10) != args[0] {
			return registrationFailure("Specify a positive issue number.")
		}
		path, _, err := checkoutRoot(ctx, project)
		if err != nil {
			return err
		}
		target, err := store.MessageRecipient(ctx, home, path, issue)
		if err != nil {
			return registrationFailure("Select an enabled checkout during an active coding or review turn. Check batonic status --issue N.")
		}
		var m store.Instruction
		if stdin {
			data, err := readMessageInput(ctx, cmd.InOrStdin())
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return registrationFailure("Cannot read task context from stdin.")
			}
			m.Text = string(data)
		} else {
			m.Text = args[1]
		}
		var id [16]byte
		rand.Read(id[:])
		m.ID = hex.EncodeToString(id[:])
		if !m.Valid() {
			return registrationFailure("Provide nonblank UTF-8 context without NUL, at most 4096 bytes.")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err = controlEndpoint.SendMessage(ctx, home, ipc.Message{Target: target, Instruction: m})
		if errors.Is(err, ipc.ErrRefused) {
			return registrationFailure("Message refused. Check the current run, remaining turns, existing queue and private database permissions.")
		}
		if err != nil {
			return registrationFailure("Queue unconfirmed. Check the running daemon and use batonic task message --status " + m.ID + " before resending.")
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Queued %s for %s on project %d issue %d, run %d version %d at %s. Check batonic task message --status %s.\n", m.ID, target.Role, target.Project, issue, target.Run, target.Version, target.Revision, m.ID)
		return err
	}}
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error { return errInvalidArguments })
	cmd.Flags().StringVar(&project, "project", ".", "Registered checkout or subdirectory")
	cmd.Flags().BoolVar(&stdin, "stdin", false, "Read context from standard input")
	cmd.Flags().StringVar(&receipt, "status", "", "Look up a message ID without sending")
	cmd.SetHelpTemplate("Usage:\n  batonic task message ISSUE TEXT [--project PATH]\n  batonic task message ISSUE --stdin [--project PATH]\n  batonic task message --status ID\n")
	return cmd
}

// readMessageInput bounds the read and lets the CLI exit even when inherited
// stdin is a blocking descriptor that Close cannot immediately interrupt.
func readMessageInput(ctx context.Context, in io.Reader) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(in, store.MessageLimit+1))
		done <- result{data, err}
	}()
	select {
	case r := <-done:
		return r.data, r.err
	case <-ctx.Done():
		if c, ok := in.(io.Closer); ok {
			// Closing a non-pollable file may itself wait for the read.
			go func() { _ = c.Close() }()
		}
		return nil, ctx.Err()
	}
}
