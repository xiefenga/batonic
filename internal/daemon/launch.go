package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/credential"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workspace"
)

func identity(p store.Project, role github.Role) (github.ProcessIdentity, *github.TokenSource, func() bool, error) {
	app := p.Coder
	if role == github.Reviewer {
		app = p.Reviewer
	}
	binding := github.Binding{
		Host: p.Host, OwnerID: p.OwnerID, AppID: app.AppID,
		BotID: app.BotID, RepositoryID: p.RepositoryID, InstallationID: app.InstallationID, Role: role,
	}
	if p.Identity == store.Personal && role == github.Coder {
		binding.Personal = true
		return github.ProcessIdentity{Binding: binding, Repository: p.Repository, BotLogin: app.BotLogin, OwnerName: p.AuthorName, OwnerEmail: p.AuthorEmail}, github.PersonalSource(binding, p.Repository, app.BotLogin), func() bool { return true }, nil
	}
	key := credential.Key{Host: p.Host, OwnerID: p.OwnerID, AppID: app.AppID, Role: string(role)}
	pem, err := key.Get()
	if err != nil {
		return github.ProcessIdentity{}, nil, nil, err
	}
	defer clear(pem)
	expected := sha256.Sum256(pem)
	current := func() bool {
		value, err := key.Get()
		defer clear(value)
		return err == nil && sha256.Sum256(value) == expected
	}
	tokens, err := github.NewTokenSource(binding, pem)
	return github.ProcessIdentity{Binding: binding, Repository: p.Repository, BotLogin: app.BotLogin, OwnerName: p.AuthorName, OwnerEmail: p.AuthorEmail}, tokens, current, err
}

type managed struct {
	*agent.Server
	env io.Closer
}

var errEnvironmentCleanup = errors.New("cannot clean up agent environment")

func (m managed) Close() error {
	treeErr := m.Server.Close()
	envErr := m.env.Close()
	if treeErr != nil {
		return treeErr
	}
	if envErr != nil {
		return errEnvironmentCleanup
	}
	return nil
}

// Only a known environment-only failure proves the process tree exited.
func closeReason(err error) string {
	if errors.Is(err, errEnvironmentCleanup) {
		return "interrupted"
	}
	return terminationUnconfirmed
}

// Pass only basic runtime settings and the user's explicit agent environment.
// ProcessIdentity additionally strips inherited Git and hosting credentials.
func environment(extra map[string]string) []string {
	var env []string
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(k) {
		case "PATH", "HOME", "USER", "SHELL", "LANG", "LC_ALL", "TMPDIR", "TMP", "TEMP", "USERPROFILE", "SYSTEMROOT", "COMSPEC", "APPDATA", "LOCALAPPDATA", "PATHEXT", "WINDIR", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME":
			env = append(env, entry)
		}
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

func (d dispatcher) launch(ctx context.Context, t store.Task, id github.ProcessIdentity, tokens *github.TokenSource) (coder, error) {
	return d.launchRun(ctx, t, id, tokens, "implement", t.Workspace)
}

// No ACP process or remote mutation started. Any baseline fetch has
// already returned successfully with an empty process tree.
var errBeforeLaunch = errors.New("stopped before process launch")

func (d dispatcher) launchRun(ctx context.Context, t store.Task, id github.ProcessIdentity, tokens *github.TokenSource, purpose, path string) (coder, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, errors.Join(errBeforeLaunch, err)
	}
	guard := &turnGuard{d: d, run: t}
	var fetching atomic.Bool
	id.Authorize = func(request context.Context) (bool, bool) {
		if ctx.Err() != nil {
			return false, false
		}
		return guard.githubAccess(request, purpose, id.Binding.Personal, fetching.Load())
	}
	id.AllowToken = guard.allowToken
	if purpose == "review" {
		id.Submission = guard.beginSubmission
	}
	env, err := id.Start(ctx, exe, environment(d.cfg.Agents[t.Agent].Env), tokens)
	if err != nil {
		return nil, errors.Join(errBeforeLaunch, err)
	}
	server, err := d.startAgent(ctx, t, purpose, path, env, env.Env, func(dir, ref string) error {
		fetching.Store(true)
		defer fetching.Store(false)
		return env.Fetch(ctx, dir, id.Repository, t.Target, ref)
	})
	if err != nil {
		return server, err
	}
	guard.coder = server
	return guard, nil
}

// A personal polling token can push. Only the supervised fetch may receive
// it during a sync. The supervisor publishes separately after the agent exits.
func (g *turnGuard) githubAccess(ctx context.Context, purpose string, personal, fetching bool) (bool, bool) {
	t := g.run
	writing := g.turn.Load() != nil
	if t.SyncTarget != "" {
		if personal && (!fetching || writing) {
			return false, false
		}
		return t.Phase == "Repairing" && g.d.compatible(ctx, t), false
	}
	if personal && !writing && !fetching {
		return false, false
	}
	return writing || purpose == "implement" && g.d.compatible(ctx, t), writing
}

func (d dispatcher) startAgent(ctx context.Context, t store.Task, purpose, path string, env io.Closer, values []string, fetch func(string, string) error) (coder, error) {
	success := false
	defer func() {
		if !success {
			_ = env.Close()
		}
	}()
	launchEnv, err := d.workspaceEnv(ctx, t, purpose, path, values, fetch)
	if err != nil {
		return nil, err
	}
	// A baseline fetch or remote identity check may have taken a long time.
	if ctx.Err() == nil && !d.compatible(ctx, t) {
		return nil, errRevoked
	}
	command, err := d.agentCommand(t.Agent, purpose, path, launchEnv)
	if err != nil {
		return nil, err
	}
	command.RecordTree = func(key string) error { return d.db.RecordTree(ctx, t, key) }
	server, err := agent.Start(ctx, command)
	if err != nil {
		return nil, err
	}
	success = true
	return managed{server, env}, nil
}

func (d dispatcher) agentCommand(name, purpose, path string, launchEnv []string) (agent.Command, error) {
	cfg := d.cfg.Agents[name]
	options := maps.Clone(cfg.Options)
	role, model := agent.Coder, d.cfg.Coding.Model
	if purpose == "review" {
		role, model = agent.Reviewer, d.cfg.Review.Model
	}
	if model != "" {
		if options == nil {
			options = map[string]string{}
		}
		if v, ok := options["model"]; ok && v != model {
			return agent.Command{}, agent.ErrOptions
		}
		options["model"] = model
	}
	command := agent.Command{
		LocalReview: d.p.Local && role == agent.Reviewer, Agent: name, Role: role, Path: cfg.Command, Args: cfg.Args, Dir: path,
		Env: launchEnv, Options: options, MaxTurns: d.cfg.Execution.MaxTurns,
	}
	if err := command.ApplyCodexDefaults(d.home); err != nil {
		return agent.Command{}, err
	}
	// GitLab isolates HOME in a per-run temporary directory. Keep Codex
	// sessions across repairs without changing the Git or glab environment.
	if d.lab != nil && role == agent.Coder && (cfg.Command == "codex-acp" || cfg.Command == "codex-acp.exe") && cfg.Env["CODEX_HOME"] == "" {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return agent.Command{}, agent.ErrOptions
		}
		command.Env = append(command.Env, "CODEX_HOME="+filepath.Join(home, ".codex"))
	}
	return command, nil
}

var errFetchVerification = errors.New("cannot verify fetched target")
var errBaselineFetch = errors.New("cannot fetch initial baseline")
var errWorkspace = errors.New("cannot verify managed workspace")

func (d dispatcher) workspaceEnv(ctx context.Context, t store.Task, purpose, path string, env []string, fetch func(string, string) error) ([]string, error) {
	if purpose == "review" {
		return env, nil
	}
	tree := d.tree(t.Issue)
	rev := workspace.Revision{SHA: t.HeadSHA, Branch: t.Branch}
	if purpose == "repair" && t.SyncTarget != "" {
		if err := tree.FetchSync(ctx, path, rev, t.BaselineSHA, t.SyncTarget, fetch); err != nil {
			if errors.Is(err, agent.ErrTerminationUnconfirmed) {
				return nil, err
			}
			return nil, errors.Join(errWorkspace, err)
		}
	} else if purpose == "implement" && t.HeadSHA == "" {
		rev = workspace.Revision{SHA: t.BaselineSHA}
		prepared, err := tree.FetchCodingBaseline(ctx, rev.SHA, func(dir, ref string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := fetch(dir, ref); err != nil {
				if errors.Is(err, agent.ErrFetchNotStarted) && ctx.Err() != nil {
					return ctx.Err()
				}
				// RunFetch reports a completed failure only after checking
				// the tree. A raw exit status provides no such guarantee.
				var failure agent.FetchFailure
				interrupted := ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
				if interrupted || (!errors.As(err, &failure) && !errors.Is(err, agent.ErrFetchNotStarted)) {
					return errors.Join(errBaselineFetch, agent.ErrTerminationUnconfirmed)
				}
				return errors.Join(errBaselineFetch, err)
			}
			return nil
		}, func(fetched string) error {
			tip, err := d.publication(ctx, t, nil)
			if err != nil {
				return errors.Join(errFetchVerification, err)
			}
			if tip != fetched {
				return errors.Join(errFetchVerification, platform.ErrTargetChanged)
			}
			if !d.active(ctx, t) {
				return errors.Join(errFetchVerification, store.ErrStale)
			}
			return nil
		})
		if errors.Is(err, errFetchVerification) || errors.Is(err, errBaselineFetch) {
			return nil, err
		}
		if err != nil {
			return nil, coderSetupError(ctx, err)
		}
		if prepared != path {
			return nil, errWorkspace
		}
	} else if purpose != "repair" && purpose != "implement" {
		return nil, errWorkspace
	}
	if purpose == "repair" {
		proof, e := d.db.Recovery(ctx, t)
		if e != nil {
			return nil, coderSetupError(ctx, e)
		}
		if proof.Purpose == "resume_repair" {
			tip, e := d.db.GitHubTarget(ctx, t)
			if e != nil {
				return nil, coderSetupError(ctx, e)
			}
			bare, admin, e := tree.ResumeDirectories(ctx, path, rev, tip)
			if e != nil {
				return nil, coderSetupError(ctx, e)
			}
			return append(env, "BATONIC_MANAGED_GIT_DIR="+bare, "BATONIC_CODER_GIT_DIR="+admin), nil
		}
	}
	return preparedCoderEnv(ctx, tree, path, rev, env)
}

// Local Git commands have returned and any supervised fetch either never
// started or completed successfully. Keep mismatches distinct from cancellation.
func coderSetupError(ctx context.Context, err error) error {
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return errors.Join(errBeforeLaunch, ctx.Err())
	}
	return errWorkspace
}

// Both Coder paths are now read-only until ACP starts. For initial coding,
// FetchBaseline has verified the checkout and RunFetch has reaped the tree.
func preparedCoderEnv(ctx context.Context, tree workspace.Tree, path string, rev workspace.Revision, env []string) ([]string, error) {
	bare, admin, err := tree.CoderDirectories(ctx, path, rev)
	if err != nil {
		return nil, coderSetupError(ctx, err)
	}
	return append(env, "BATONIC_MANAGED_GIT_DIR="+bare, "BATONIC_CODER_GIT_DIR="+admin), nil
}
