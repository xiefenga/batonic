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
	"github.com/xiefenga/batonic/internal/credential"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workspace"
)

func gitLabCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "register-gitlab <path> --host <origin> [--owner <username>]", Short: "Register GitLab with glab or project tokens from stdin"}
	var mode string
	cmd.Flags().StringVar(&mode, "identity", "", "personal, single-bot or dual-bot (legacy default)")
	run := gitLabFlags(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error { return run(cmd, args, mode, false) }
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return registrationFailure("Check 'batonic project register-gitlab --help'.")
	})
	return cmd
}
func gitLabFlags(cmd *cobra.Command) func(*cobra.Command, []string, string, bool) error {
	var host, caFile string
	var allowMismatch, allowHTTP bool
	run := func(cmd *cobra.Command, args []string, mode string, auto bool) error {
		owner, _ := cmd.Flags().GetString("owner")
		if auto && !cmd.Flags().Changed("host") {
			host = "https://gitlab.com"
		}
		if len(args) != 1 || host == "" || cmd.Flags().Changed("identity") && mode == "" {
			return registrationFailure("Specify a checkout, --host https://gitlab.example.com and --owner username.")
		}
		project := gitlab.Project{Host: host, Owner: owner, AllowHTTP: allowHTTP, AllowAdvertisedOriginMismatch: allowMismatch}
		if !project.ValidOrigin() {
			return registrationFailure("Use an HTTPS origin or explicitly specify --allow-http only with an HTTP origin. Use a DNS name, IPv4 or bracketed canonical IPv6 and optional port.")
		}
		if allowHTTP && cmd.Flags().Changed("ca-file") {
			return registrationFailure("Use --ca-file only with HTTPS. Remove --allow-http.")
		}
		ctx := cmd.Context()
		checkout, err := inspectRemote(ctx, args[0], project.RepositoryPath, "GitLab")
		if err != nil {
			return err
		}
		if err := workspace.CheckRemoteProxies(ctx, checkout.path); err != nil {
			return registrationFailure(err.Error())
		}
		if cmd.Flags().Changed("ca-file") {
			project.CAPEM, err = gitlab.LoadCA(caFile, checkout.path)
			if err != nil {
				return registrationFailure("Use --ca-file only with HTTPS and an absolute path to a trusted, valid PEM certificate file outside the checkout.")
			}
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
		project.Repository = checkout.repository
		old, e := db.FindGitLab(ctx, checkout.path)
		if e != nil && !errors.Is(e, store.ErrNotFound) {
			return registrationFailure("Verify the existing GitLab registration.")
		}
		if mode == "" {
			switch {
			case old.ID != 0:
				mode = string(old.Identity.Mode())
			case auto:
				mode = string(store.Personal)
			default:
				mode = string(store.DualBot)
			}
		}
		if project.Owner == "" {
			project.Owner = old.Owner
		}
		id, err := registerGitLabMode(ctx, db, checkout, project, cmd.InOrStdin(), cmd.ErrOrStderr(), gitlab.Project.Verify, store.Identity(mode))
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Registered GitLab project %d. Use project poll to run one foreground pass.\n", id)
		return err
	}
	cmd.Flags().StringVar(&caFile, "ca-file", "", "Absolute path to trusted PEM roots outside the checkout (HTTPS only)")
	cmd.Flags().BoolVar(&allowHTTP, "allow-http", false, "Accept cleartext HTTP exposure of tokens and code for this project")
	cmd.Flags().BoolVar(&allowMismatch, "allow-advertised-origin-mismatch", false, "Allow only the advertised clone origin to differ behind a reverse proxy")
	cmd.Flags().StringVar(&host, "host", "", "Trusted GitLab origin (HTTPS by default)")
	if cmd.Flags().Lookup("owner") == nil {
		cmd.Flags().String("owner", "", "Personal GitLab username")
	}
	return run
}

type verifyGitLab func(gitlab.Project, context.Context, string, string) (gitlab.Binding, []string, error)

func registerGitLab(ctx context.Context, db *store.Store, c checkout, project gitlab.Project, in io.Reader, guide io.Writer, verify verifyGitLab) (int64, error) {
	return registerGitLabMode(ctx, db, c, project, in, guide, verify, store.DualBot)
}
func registerGitLabMode(ctx context.Context, db *store.Store, c checkout, project gitlab.Project, in io.Reader, guide io.Writer, verify verifyGitLab, mode store.Identity) (int64, error) {
	old, err := db.FindGitLab(ctx, c.path)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return 0, registrationFailure("Check the saved GitLab registration.")
	}
	changed := registrationFailure("GitLab project, trust settings, owner, author or bot identity changed. Verify the existing registration.")
	if old.ID != 0 && old.Identity.Mode() != mode || mode != store.DualBot && !mode.Local() || mode != store.Personal && project.Owner == "" {
		return 0, registrationFailure("Check --identity and --owner. Existing GitLab modes cannot change.")
	}
	project.Personal = mode == store.Personal
	// Rotation inherits the registered policy and cannot broaden it.
	if project.CAPEM == "" {
		project.CAPEM = old.CAPEM
	}
	if old.ID != 0 && old.AllowAdvertisedOriginMismatch {
		project.AllowAdvertisedOriginMismatch = true
	}
	if old.ID != 0 && (old.Project != project || old.AuthorName != c.name || old.AuthorEmail != c.email) {
		return 0, changed
	}
	if !project.ValidOrigin() {
		return 0, registrationFailure("Check the GitLab origin and --allow-http.")
	}
	if project.AllowHTTP {
		if _, err := fmt.Fprintf(guide, "Warning: HTTP to %s exposes tokens and code in cleartext and cannot authenticate the server. Use HTTPS whenever possible.\n", project.Host); err != nil {
			return 0, registrationFailure("Cannot report GitLab HTTP exposure warning.")
		}
	}
	p := store.GitLabProject{ID: old.ID, Path: c.path, AuthorName: c.name, AuthorEmail: c.email, Project: project, Version: old.Version}
	if mode.Local() {
		p.Identity = mode
	}
	if project.Personal {
		token, e := credential.LoginToken(ctx, "glab", strings.SplitN(project.Host, "://", 2)[1])
		if e != nil {
			return 0, registrationFailure("Check glab auth login for the trusted host.")
		}
		b, _, e := verify(project, ctx, "Coder", token)
		if e != nil {
			return 0, registrationFailure("Check the glab account, Developer access, project and trusted origin.")
		}
		project.Owner = b.Owner
		if b.Project != project || b.Role != "Coder" || b.Bot.ID != b.OwnerID {
			return 0, changed
		}
		p.Project, p.ProjectID, p.OwnerID, p.Coder = project, b.ProjectID, b.OwnerID, b.Bot
		if old.ID != 0 && p != old {
			return 0, changed
		}
		if e = explainIdentity(guide, mode, p.Owner, p.OwnerID); e != nil {
			return 0, e
		}
		p.Version = rand.Text()
		id, e := db.RegisterGitLab(ctx, p, old.Version)
		if e != nil {
			return 0, changed
		}
		return id, nil
	}
	if f, ok := in.(*os.File); ok {
		if stat, e := f.Stat(); e != nil || stat.Mode()&os.ModeCharDevice != 0 {
			return 0, registrationFailure("Pipe the Coder and Reviewer project tokens on separate lines from a secret manager.")
		}
	}
	raw, err := io.ReadAll(io.LimitReader(in, 8193))
	defer clear(raw)
	tokens := strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n"), "\n")
	if err != nil || len(raw) > 8192 || len(tokens) < 1 || tokens[0] == "" || mode == store.SingleBot && len(tokens) != 1 || mode == store.DualBot && (len(tokens) != 2 || tokens[1] == "" || tokens[0] == tokens[1]) {
		return 0, registrationFailure("Pipe one Coder token for single-bot or two distinct tokens for dual-bot, Coder first.")
	}
	roles := []string{"Coder", "Reviewer"}[:len(tokens)]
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
	if err := explainIdentity(guide, mode, p.Coder.Username, p.Coder.ID); err != nil {
		return 0, err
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
