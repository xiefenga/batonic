package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/credential"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
)

// Only fixed, user-facing guidance can be surfaced by the CLI error handler.
type registrationError struct{ message string }

func (e *registrationError) Error() string { return e.message }

func registrationFailure(message string) error { return &registrationError{message} }

type projectRegistry interface {
	Find(context.Context, string) (store.Project, error)
	Register(context.Context, store.Project) (int64, error)
}

type registrationServices struct {
	personal   func(context.Context, string) (github.Binding, string, error)
	lookupPath func(string) (string, error)
	owner      func(context.Context, string) (int64, error)
	create     func(context.Context, github.Registration, func(string) error, func(context.Context, github.App, []byte) error) (github.App, error)
	lookup     func(context.Context, int64, int64, github.Role, []byte) (github.App, error)
	verify     func(context.Context, github.App, []byte, string) (github.Binding, []string, error)
}

type registerOptions struct {
	mode            string
	botFlags        bool
	owner, suffix   string
	coder, reviewer int64
	public          bool
}

func newProjectCommand() *cobra.Command {
	return projectCommand(registrationServices{
		personal: github.Personal, lookupPath: exec.LookPath, owner: github.LookupOwner, create: github.RegisterApp, lookup: github.LookupApp, verify: verifyRole,
	})
}

func projectCommand(s registrationServices) *cobra.Command {
	var options registerOptions
	var lab func(*cobra.Command, []string, string, bool) error
	project := &cobra.Command{Use: "project", Short: "Manage trusted local projects", RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 {
			return errInvalidArguments
		}
		return cmd.Help()
	}}
	project.SetHelpTemplate("Usage:\n  batonic project register <path> [flags]\n  batonic project register-gitlab <path> --host <origin> --owner <username>\n  batonic project register-merger <path> [--app-id ID]\n  batonic project enable <path>\n  batonic project disable <path>\n  batonic project poll <path> [--issue number]\n\nRegister only trusted checkouts. This does not start polling.\n\n{{.LocalFlags.FlagUsages}}")
	register := &cobra.Command{
		Use: "register <path>", Short: "Verify and register a trusted GitHub or GitLab checkout",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return registrationFailure("Specify one trusted checkout with 'batonic project register <path>'.")
			}
			if (cmd.Flags().Changed("coder-app") && options.coder <= 0) || (cmd.Flags().Changed("reviewer-app") && options.reviewer <= 0) || (options.coder != 0 && options.coder == options.reviewer) {
				return registrationFailure("Provide distinct positive GitHub App IDs for Coder and Reviewer.")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			options.botFlags = cmd.Flags().Changed("coder-app") || cmd.Flags().Changed("reviewer-app") || cmd.Flags().Changed("public-apps") || cmd.Flags().Changed("app-suffix")
			if cmd.Flags().Changed("identity") && options.mode == "" {
				return registrationFailure("Specify personal, single-bot or dual-bot.")
			}
			_, git, e := checkoutRoot(cmd.Context(), args[0])
			if e != nil {
				return e
			}
			if cmd.Flags().Changed("host") || strings.HasPrefix(git("remote", "get-url", "--all", git("remote")), "https://gitlab.com/") {
				if options.botFlags {
					return registrationFailure("GitHub App flags cannot be used with GitLab.")
				}
				return lab(cmd, args, options.mode, true)
			}
			if cmd.Flags().Changed("allow-http") || cmd.Flags().Changed("allow-advertised-origin-mismatch") || cmd.Flags().Changed("ca-file") {
				return registrationFailure("Specify the GitLab --host for transport settings.")
			}
			return s.runRegistration(cmd, args[0], options)
		},
	}
	register.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return registrationFailure("Check registration flags with 'batonic project register --help'.")
	})
	flags := register.Flags()
	flags.StringVar(&options.mode, "identity", "", "personal (new default), single-bot or dual-bot")
	flags.StringVar(&options.owner, "owner", "", "Owner login (GitHub Apps default to github.username)")
	flags.Int64Var(&options.coder, "coder-app", 0, "Reuse the Coder App ID and its stored key")
	flags.Int64Var(&options.reviewer, "reviewer-app", 0, "Reuse the Reviewer App ID and its stored key")
	flags.StringVar(&options.suffix, "app-suffix", "", "Append up to eight letters or digits to new App names")
	flags.BoolVar(&options.public, "public-apps", false, "Allow new Apps to be installed outside the owner's account")
	lab = gitLabFlags(register)
	project.AddCommand(register, mergerCommand(), gitLabCommand(), pollCommand(), enableCommand(true), enableCommand(false))
	return project
}

func (s registrationServices) runRegistration(cmd *cobra.Command, path string, options registerOptions) error {
	ctx := cmd.Context()
	checkout, err := inspectCheckout(ctx, path)
	if err != nil {
		return err
	}
	home, err := config.Home()
	if err != nil {
		return registrationFailure("Configure a user home or set BATONIC_HOME to an absolute directory.")
	}
	db, err := store.Open(ctx, home)
	if err != nil {
		return registrationFailure("Check the Batonic home directory and access to batonic.db.")
	}
	defer func() { _ = db.Close() }()
	id, err := s.register(ctx, db, home, checkout, options, cmd.ErrOrStderr())
	if err != nil {
		if ctx.Err() != nil {
			return registrationFailure("Registration interrupted. Reuse saved App IDs when retrying.")
		}
		return err
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Registered GitHub project %d (%s). Polling is disabled.\n", id, checkout.repository); err != nil {
		return registrationFailure("Registration saved. Check access to standard output.")
	}
	return nil
}

func (s registrationServices) register(ctx context.Context, db projectRegistry, home string, c checkout, o registerOptions, guide io.Writer) (int64, error) {
	old, err := db.Find(ctx, c.path)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return 0, registrationFailure("Check the saved project registration in batonic.db.")
	}
	cfg, err := config.Load(home, old.ID)
	if err != nil {
		return 0, registrationFailure("Check global and project config.yaml settings under the Batonic home.")
	}
	mode := store.Identity(o.mode)
	if mode == "" {
		switch {
		case old.ID != 0:
			mode = old.Identity.Mode()
		case o.botFlags:
			mode = store.DualBot
		default:
			mode = store.Personal
		}
	}
	if old.ID != 0 && old.Identity.Mode() != mode || mode == store.Personal && o.botFlags || mode == store.SingleBot && o.reviewer != 0 || !mode.Local() && mode != store.DualBot {
		return 0, registrationFailure("Check --identity and App flags. Existing project identities cannot change.")
	}
	if mode == store.Personal {
		if o.owner == "" {
			o.owner = cfg.GitHub.Username
		}
		b, login, e := s.personal(ctx, c.repository)
		if e != nil || !b.Personal || b.OwnerID != b.BotID || o.owner != "" && !strings.EqualFold(o.owner, login) {
			return 0, registrationFailure("Check gh auth login on github.com, the selected account and repository push permission.")
		}
		p := store.Project{Identity: mode, ID: old.ID, Path: c.path, Host: b.Host, OwnerID: b.OwnerID, OwnerLogin: login, Repository: c.repository, RepositoryID: b.RepositoryID, AuthorName: c.name, AuthorEmail: c.email, Coder: store.App{BotID: b.BotID, BotLogin: login}}
		if old.ID != 0 && p != old {
			return 0, registrationFailure("GitHub login, repository or Git author changed. Restore the registered identity.")
		}
		if err := explainIdentity(guide, mode, login, b.BotID); err != nil {
			return 0, err
		}
		id, e := db.Register(ctx, p)
		if e != nil {
			return 0, registrationFailure("Check the existing registration and batonic.db permissions.")
		}
		return id, nil
	}
	if err := checkTools(cfg, s.lookupPath); err != nil {
		return 0, err
	}
	if o.owner == "" {
		o.owner = cfg.GitHub.Username
	}
	if old.ID != 0 {
		if o.owner == "" {
			o.owner = old.OwnerLogin
		}
		if !strings.EqualFold(old.OwnerLogin, o.owner) || !strings.EqualFold(old.Repository, c.repository) || old.AuthorName != c.name || old.AuthorEmail != c.email ||
			o.coder != 0 && o.coder != old.Coder.AppID || o.reviewer != 0 && o.reviewer != old.Reviewer.AppID {
			return 0, registrationFailure("The owner, Git identity, remote or Apps changed. Verify the existing registration.")
		}
		o.owner, o.coder, o.reviewer = old.OwnerLogin, old.Coder.AppID, old.Reviewer.AppID
		c.repository = old.Repository
	}
	if o.owner == "" {
		return 0, registrationFailure("Set --owner to your personal GitHub login or configure github.username.")
	}
	account, _, _ := strings.Cut(c.repository, "/")
	if !o.public && (o.coder == 0 || mode == store.DualBot && o.reviewer == 0) && !strings.EqualFold(o.owner, account) {
		return 0, registrationFailure("For another account's repository, reuse installed Apps or explicitly allow new public Apps with --public-apps.")
	}
	ownerID, err := s.owner(ctx, o.owner)
	if err != nil || ownerID <= 0 || old.ID != 0 && old.OwnerID != ownerID {
		return 0, registrationFailure("Verify the personal GitHub login, numeric owner and GitHub API access.")
	}
	p := store.Project{Identity: mode, ID: old.ID, Path: c.path, Host: "github.com", OwnerID: ownerID, OwnerLogin: o.owner, Repository: c.repository, RepositoryID: old.RepositoryID, AuthorName: c.name, AuthorEmail: c.email}
	for _, role := range []github.Role{github.Coder, github.Reviewer} {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		id, target := o.coder, &p.Coder
		if role == github.Reviewer {
			if mode == store.SingleBot {
				break
			}
			id, target = o.reviewer, &p.Reviewer
		}
		opts := github.Registration{OwnerID: ownerID, Username: o.owner, Role: role, Suffix: o.suffix, Public: o.public}
		app, repoID, err := s.bind(ctx, opts, id, c.repository, guide)
		if err != nil {
			return 0, err
		}
		if repoID <= 0 || p.RepositoryID != 0 && repoID != p.RepositoryID {
			return 0, registrationFailure("Both Apps must identify the same registered repository.")
		}
		p.RepositoryID = repoID
		*target = app
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err := explainIdentity(guide, mode, p.Coder.BotLogin, p.Coder.BotID); err != nil {
		return 0, err
	}
	id, err := db.Register(ctx, p)
	if err != nil {
		return 0, registrationFailure("Check for a conflicting project, owner or App binding and verify access to batonic.db.")
	}
	return id, nil
}

func (s registrationServices) bind(ctx context.Context, opts github.Registration, id int64, repo string, guide io.Writer) (store.App, int64, error) {
	role := string(opts.Role)
	key := credential.Key{Host: "github.com", OwnerID: opts.OwnerID, AppID: id, Role: role}
	if id == 0 {
		_, err := s.create(ctx, opts, func(link string) error {
			_, err := fmt.Fprintf(guide, "Open this local link to create the %s App. Keep the suggested name.\n%s\n", role, link)
			return err
		}, func(_ context.Context, app github.App, pem []byte) error {
			key.AppID = app.AppID
			if err := key.Set(pem); err != nil {
				return err
			}
			_, err := fmt.Fprintf(guide, "Saved %s App. To resume, include --%s-app %d.\n", role, strings.ToLower(role), app.AppID)
			return err
		})
		if err != nil {
			return store.App{}, 0, registrationFailure("Check the " + role + " App name, owner, permissions and unlocked credential store. For a name collision, retry with --app-suffix.")
		}
	}
	pem, err := key.Get()
	if err != nil {
		return store.App{}, 0, registrationFailure("Check the " + role + " App ID and unlock the system credential store for its registered owner.")
	}
	defer clear(pem)
	app, err := s.lookup(ctx, opts.OwnerID, key.AppID, opts.Role, pem)
	if err != nil || app.Host != key.Host || app.OwnerID != opts.OwnerID || app.AppID != key.AppID || app.BotID <= 0 || app.Role != opts.Role {
		return store.App{}, 0, registrationFailure("Check the " + role + " App key, owner, bot identity and permissions.")
	}
	binding, warnings, err := s.verify(ctx, app, pem, repo)
	if errors.Is(err, github.ErrInstallationPending) {
		_, _ = fmt.Fprintf(guide, "Install the %s App for %s using Only select repositories.\n%s\n", role, repo, app.InstallURL())
		return store.App{}, 0, registrationFailure("Rerun registration with the saved App IDs after installation or organization approval.")
	}
	if err != nil || binding.Host != app.Host || binding.Role != app.Role || binding.OwnerID != app.OwnerID || binding.AppID != app.AppID || binding.BotID != app.BotID || binding.InstallationID <= 0 {
		return store.App{}, 0, registrationFailure("Check the " + role + " App installation, selected repository and role permissions.")
	}
	for _, warning := range warnings {
		if _, err := fmt.Fprintln(guide, "Warning:", warning); err != nil {
			return store.App{}, 0, registrationFailure("Cannot display repository protection warnings. Check standard error.")
		}
	}
	return store.App{AppID: app.AppID, BotID: app.BotID, InstallationID: binding.InstallationID, Slug: app.Slug, BotLogin: app.BotLogin, KeyRef: key.Reference()}, binding.RepositoryID, nil
}

func verifyRole(ctx context.Context, app github.App, pem []byte, repo string) (github.Binding, []string, error) {
	binding, err := github.VerifyInstallation(ctx, app, pem, repo)
	if err != nil {
		return github.Binding{}, nil, err
	}
	source, err := github.NewTokenSource(binding, pem)
	if err != nil {
		return github.Binding{}, nil, err
	}
	if _, err := source.Token(ctx); err != nil {
		return github.Binding{}, nil, err
	}
	if app.Role == github.Reviewer {
		return binding, nil, nil
	}
	branch, err := source.DefaultBranch(ctx, repo)
	if err != nil {
		return github.Binding{}, nil, err
	}
	warnings, err := source.Protection(ctx, repo, branch)
	return binding, warnings, err
}

func explainIdentity(w io.Writer, mode store.Identity, login string, id int64) error {
	review := "native Reviewer bot"
	if mode.Local() {
		review = "local review only, no platform approval"
	}
	warning := ""
	if mode == store.Personal {
		warning = " The personal login may write other repositories or merge changes. Verify branch protections manually."
	}
	if _, err := fmt.Fprintf(w, "%s: %s (ID %d) commits, pushes and opens changes. %s.%s\n", mode, login, id, review, warning); err != nil {
		return registrationFailure("Cannot display project permissions. Check standard error.")
	}
	return nil
}
