package cli

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/daemon"
	"github.com/xiefenga/batonic/internal/store"
)

func mergerCommand() *cobra.Command {
	var appID int64
	cmd := &cobra.Command{Use: "register-merger <path>", Short: "Register a dedicated Merger from stdin without enabling merges", RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 || cmd.Flags().Changed("app-id") && appID <= 0 {
			return registrationFailure("Specify a registered root and, for GitHub, a positive --app-id.")
		}
		path, err := filepath.Abs(args[0])
		if err == nil {
			path, err = filepath.EvalSymlinks(path)
		}
		if err != nil {
			return registrationFailure("Specify the registered checkout root.")
		}
		home, err := config.Home()
		if err != nil {
			return registrationFailure("Check BATONIC_HOME.")
		}
		ctx := cmd.Context()
		db, err := store.Open(ctx, home)
		if err != nil {
			return registrationFailure("Check access to batonic.db.")
		}
		defer func() { _ = db.Close() }()
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 65537))
		defer clear(data)
		if err != nil || len(data) == 0 || len(data) > 65536 {
			return registrationFailure("Supply one Merger App PEM or GitLab project token on stdin.")
		}
		if err := daemon.RegisterMerger(ctx, db, path, appID, data); err != nil {
			return registrationFailure("Check the registered project, separate Merger identity, permissions and system keyring.")
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "Registered the Merger. Manual merge policy is unchanged.")
		return err
	}}
	cmd.Flags().Int64Var(&appID, "app-id", 0, "Dedicated GitHub App ID (omit for GitLab)")
	return cmd
}
