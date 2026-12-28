package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
)

func gitLabCommand() *cobra.Command {
	var host, owner string
	var allowMismatch bool
	cmd := &cobra.Command{
		Use:   "register-gitlab <path> --host <https-origin> --owner <username>",
		Short: "Register or rotate GitLab project tokens from stdin (Coder then Reviewer, one per line)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 || owner == "" || host == "" {
				return registrationFailure("Specify a checkout, --host https://gitlab.example.com and --owner username.")
			}
			ctx := cmd.Context()
			checkout, err := inspectRemote(ctx, args[0], func(remote string) string { return gitlab.RepositoryPath(host, remote) }, "GitLab")
			if err != nil {
				return err
			}
			home, err := config.Home()
			if err != nil {
				return registrationFailure("Check BATONIC_HOME.")
			}
			db, err := store.Open(ctx, home)
			if err != nil {
				return registrationFailure("Check access to batonic.db.")
			}
			defer func() { _ = db.Close() }()
			project := gitlab.Project{Host: host, Repository: checkout.repository, Owner: owner, AllowAdvertisedOriginMismatch: allowMismatch}
			id, err := registerGitLab(ctx, db, checkout, project, cmd.InOrStdin(), cmd.ErrOrStderr(), gitlab.Project.Verify)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Registered GitLab project %d. Polling is disabled.\n", id)
			return err
		},
	}
	cmd.Flags().BoolVar(&allowMismatch, "allow-advertised-origin-mismatch", false, "Allow only the advertised clone origin to differ behind a reverse proxy (HTTPS still required for access)")
	cmd.Flags().StringVar(&host, "host", "", "Trusted GitLab HTTPS origin")
	cmd.Flags().StringVar(&owner, "owner", "", "Personal GitLab username")
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return registrationFailure("Check 'batonic project register-gitlab --help'.")
	})
	return cmd
}

type verifyGitLab func(gitlab.Project, context.Context, string, string) (gitlab.Binding, []string, error)

func registerGitLab(ctx context.Context, db *store.Store, c checkout, project gitlab.Project, in io.Reader, guide io.Writer, verify verifyGitLab) (int64, error) {
	old, err := db.FindGitLab(ctx, c.path)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return 0, registrationFailure("Check the saved GitLab registration.")
	}
	changed := registrationFailure("GitLab project, owner, author or bot identity changed. Verify the existing registration.")
	// Rotation inherits the registered policy and cannot broaden it.
	if old.ID != 0 && old.AllowAdvertisedOriginMismatch {
		project.AllowAdvertisedOriginMismatch = true
	}
	if old.ID != 0 && (old.Project != project || old.AuthorName != c.name || old.AuthorEmail != c.email) {
		return 0, changed
	}
	if f, ok := in.(*os.File); ok {
		if stat, e := f.Stat(); e != nil || stat.Mode()&os.ModeCharDevice != 0 {
			return 0, registrationFailure("Pipe the Coder and Reviewer project tokens on separate lines from a secret manager.")
		}
	}
	raw, err := io.ReadAll(io.LimitReader(in, 8193))
	defer clear(raw)
	tokens := strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n"), "\n")
	if err != nil || len(raw) > 8192 || len(tokens) != 2 || tokens[0] == "" || tokens[1] == "" || tokens[0] == tokens[1] {
		return 0, registrationFailure("Pipe two distinct project tokens on separate lines, Coder first.")
	}
	p := store.GitLabProject{ID: old.ID, Path: c.path, AuthorName: c.name, AuthorEmail: c.email, Project: project, Version: old.Version}
	roles := []string{"Coder", "Reviewer"}
	for i, role := range roles {
		b, warnings, e := verify(project, ctx, role, tokens[i])
		if e != nil {
			var guidance *gitlab.VerificationError
			if errors.As(e, &guidance) {
				return 0, registrationFailure(guidance.Error())
			}
			return 0, registrationFailure("Check GitLab access for the " + role + " project token.")
		}
		if b.Project != project || b.Role != role || b.Bot.ID <= 0 || b.Bot.ID == b.OwnerID || b.OwnerID <= 0 || b.ProjectID <= 0 {
			return 0, changed
		}
		if i == 0 {
			p.ProjectID, p.OwnerID, p.Coder = b.ProjectID, b.OwnerID, b.Bot
		} else {
			if b.ProjectID != p.ProjectID || b.OwnerID != p.OwnerID || b.Bot.ID == p.Coder.ID || b.Bot.Username == p.Coder.Username {
				return 0, changed
			}
			p.Reviewer = b.Bot
		}
		for _, warning := range warnings {
			if _, err := fmt.Fprintln(guide, "Warning:", warning); err != nil {
				return 0, registrationFailure("Cannot report GitLab protection warnings.")
			}
		}
	}
	if old.ID != 0 && old != p {
		return 0, changed
	}
	if _, err := fmt.Fprintln(guide, "Warning: verify push rules, MR approvals and bot merge restrictions manually. The api scope can allow code writes."); err != nil {
		return 0, registrationFailure("Cannot report GitLab protection warnings.")
	}
	p.Version = rand.Text()
	for i, role := range roles {
		if err := p.Token(role).Set(tokens[i]); err != nil {
			if i == 1 {
				_ = p.Token("Coder").Delete()
			}
			return 0, registrationFailure("Unlock the system credential store and retry GitLab registration.")
		}
	}
	id, err := db.RegisterGitLab(ctx, p, old.Version)
	if err != nil {
		for _, role := range roles {
			_ = p.Token(role).Delete()
		}
		return 0, registrationFailure("Check for conflicting GitLab registrations or concurrent rotation and verify batonic.db access.")
	}
	if old.ID != 0 {
		for _, role := range roles {
			if err := old.Token(role).Delete(); err != nil {
				_, _ = fmt.Fprintln(guide, "Warning: remove the retired "+role+" token from the system credential store.")
			}
		}
	}
	return id, nil
}
