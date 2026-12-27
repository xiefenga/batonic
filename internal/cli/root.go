// Package cli defines Batonic's command line.
package cli

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"
)

const help = `Batonic — local-first orchestration for coding agents

Usage:
  batonic help       Show this message
  batonic version    Print the build version

Early development. Workflow execution is not available yet.
`

var errInvalidArguments = errors.New("invalid arguments")

// Execute runs a fresh command tree with the supplied build version and streams.
func Execute(args []string, version string, out, errOut io.Writer) error {
	return execute(args, version, out, diagnostics(errOut, slog.LevelInfo))
}

func execute(args []string, version string, out io.Writer, log *slog.Logger) error {
	log.Debug("cli.execute")
	err := run(args, version, out)
	switch {
	case errors.Is(err, errInvalidArguments):
		log.Error("cli.invalid_arguments", "hint", usageHint)
	case err != nil:
		log.Error("cli.output_failed")
	}
	return err
}

func run(args []string, version string, out io.Writer) error {
	// The scaffold accepts only standalone flags. Cobra also accepts combined
	// flags, boolean assignments and help after a subcommand by default.
	if len(args) > 1 {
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
	root := newRoot(version, out, io.Discard)
	// A nil argument slice makes Cobra read the process arguments.
	root.SetArgs(append([]string{}, args...))
	return root.Execute()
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
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetHelpTemplate(help)
	root.CompletionOptions.DisableDefaultCmd = true
	versionFlag := root.Flags().Bool("version", false, "Print the build version")
	root.RunE = func(cmd *cobra.Command, args []string) error {
		if *versionFlag {
			return showVersion(cmd, args)
		}
		return showHelp(cmd, args)
	}
	root.SetHelpCommand(&cobra.Command{Use: "help", Args: cobra.NoArgs, RunE: showHelp})
	root.AddCommand(&cobra.Command{Use: "version", Args: cobra.NoArgs, RunE: showVersion})
	return root
}
