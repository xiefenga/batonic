// Package cli defines Batonic's command line.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"
)

const help = `Batonic — local-first orchestration for coding agents

Usage:
  batonic help                       Show this message
  batonic version                    Print the build version
  batonic status [--once] [--all] [--issue N] Watch progress or print a snapshot
  batonic task auto-merge ISSUE [--off]  Change task consent for future revisions
  batonic task merge ISSUE           Preview and confirm one PR or MR
  batonic task message ISSUE TEXT    Queue private context for the next turn
  batonic task show|open|pause|resume|cancel|retry ISSUE [--project PATH]
  batonic project register <path>    Register a trusted GitHub checkout
  batonic project register-gitlab    Register a trusted GitLab checkout
  batonic daemon                     Poll enabled projects in the foreground
  batonic daemon status|projects|tasks|reload|stop   Inspect, reload or stop the live daemon
  batonic project enable <path>      Include a registered project in daemon polling
  batonic project disable <path>     Exclude a project from daemon polling
  batonic project poll <path>        Run one GitHub or GitLab foreground pass

Foreground polling only. Manual merging is the default.
`

var errInvalidArguments = errors.New("invalid arguments")

// Execute runs a fresh command tree with the supplied build version and streams.
func Execute(ctx context.Context, args []string, version string, out, errOut io.Writer) error {
	return execute(ctx, args, version, out, errOut, diagnostics(errOut, slog.LevelInfo))
}

func execute(ctx context.Context, args []string, version string, out, errOut io.Writer, log *slog.Logger) error {
	log.Debug("cli.execute")
	err := run(ctx, args, version, out, errOut)
	var guidance *registrationError
	switch {
	case errors.Is(err, errInvalidArguments):
		log.Error("cli.invalid_arguments", "hint", usageHint)
	case errors.As(err, &guidance):
		if _, writeErr := fmt.Fprintln(errOut, guidance.Error()); writeErr != nil {
			return errors.Join(err, errors.New("cannot write registration guidance"))
		}
	case err != nil:
		log.Error("cli.output_failed")
	}
	return err
}

func run(ctx context.Context, args []string, version string, out, errOut io.Writer) error {
	// Preserve the standalone help and version forms outside the project tree.
	if len(args) > 1 && args[0] != "project" && args[0] != "status" && args[0] != "daemon" && args[0] != "task" {
		return errInvalidArguments
	}
	if len(args) == 1 {
		switch args[0] {
		case cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
			return errInvalidArguments
		case "-h", "--help", "--version":
		default:
			if strings.HasPrefix(args[0], "-") {
				return errInvalidArguments
			}
		}
	}
	root := newRoot(version, out, errOut) //nolint:contextcheck // ExecuteContext supplies ctx to RunE via cmd.Context().
	// A nil argument slice makes Cobra read the process arguments.
	root.SetArgs(append([]string{}, args...))
	return root.ExecuteContext(ctx)
}

func newRoot(version string, out, errOut io.Writer) *cobra.Command {
	showHelp := func(cmd *cobra.Command, _ []string) error {
		return cmd.Help()
	}
	showVersion := func(cmd *cobra.Command, _ []string) error {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "batonic", version)
		return err
	}
	root := &cobra.Command{
		Use: "batonic",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 {
				return errInvalidArguments
			}
			return nil
		},
		SilenceErrors: true,
		SilenceUsage:  true,
	}
	root.AddCommand(newProjectCommand(), statusCommand(), daemonCommand(), taskCommand())
	root.SetOut(out)
	root.SetErr(errOut)
	root.Version = version
	root.SetVersionTemplate("batonic {{.Version}}\n")
	root.SetHelpTemplate(help + `{{if ne .Root.Version "dev"}}
Version: {{.Root.Version}}
{{end}}`)
	root.CompletionOptions.DisableDefaultCmd = true
	root.Flags().Bool("version", false, "Print the build version")
	root.RunE = showHelp
	root.SetHelpCommand(&cobra.Command{Use: "help", Args: cobra.NoArgs, RunE: showHelp})
	root.AddCommand(&cobra.Command{Use: "version", Args: cobra.NoArgs, RunE: showVersion})
	return root
}
