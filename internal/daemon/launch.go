package daemon

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"strings"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/credential"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workspace"
)

func identity(p store.Project, role github.Role) (github.ProcessIdentity, *github.TokenSource, error) {
	app := p.Coder
	if role == github.Reviewer {
		app = p.Reviewer
	}
	binding := github.Binding{
		Host: p.Host, OwnerID: p.OwnerID, AppID: app.AppID,
		BotID: app.BotID, RepositoryID: p.RepositoryID, InstallationID: app.InstallationID, Role: role,
	}
	key := credential.Key{Host: p.Host, OwnerID: p.OwnerID, AppID: app.AppID, Role: string(role)}
	pem, err := key.Get()
	if err != nil {
		return github.ProcessIdentity{}, nil, err
	}
	defer clear(pem)
	tokens, err := github.NewTokenSource(binding, pem)
	return github.ProcessIdentity{Binding: binding, Repository: p.Repository, BotLogin: app.BotLogin, OwnerName: p.AuthorName, OwnerEmail: p.AuthorEmail}, tokens, err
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

func (d dispatcher) launchRun(ctx context.Context, t store.Task, id github.ProcessIdentity, tokens *github.TokenSource, purpose, path string) (coder, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	id.Authorize = func(request context.Context) (bool, bool) {
		if ctx.Err() != nil {
			return false, false
		}
		return d.runAccess(request, t)
	}
	env, err := id.Start(ctx, exe, environment(d.cfg.Agents[t.Agent].Env), tokens)
	if err != nil {
		return nil, err
	}
	return d.startAgent(ctx, t, purpose, path, env, env.Env, func(dir, ref string) error {
		return env.Fetch(ctx, dir, id.Repository, t.Target, ref)
	})
}

func (d dispatcher) startAgent(ctx context.Context, t store.Task, purpose, path string, env io.Closer, values []string, fetch func(string, string) error) (coder, error) {
	success := false
	defer func() {
		if !success {
			_ = env.Close()
		}
	}()
	cfg := d.cfg.Agents[t.Agent]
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
			return nil, agent.ErrOptions
		}
		options["model"] = model
	}
	launchEnv, err := d.workspaceEnv(ctx, t, purpose, path, values, fetch)
	if err != nil {
		return nil, err
	}
	server, err := agent.Start(ctx, agent.Command{
		Agent: t.Agent, Role: role, Path: cfg.Command, Args: cfg.Args, Dir: path,
		Env: launchEnv, Options: options, MaxTurns: d.cfg.Execution.MaxTurns,
	})
	if err != nil {
		return nil, err
	}
	success = true
	return managed{server, env}, nil
}

var errBaselineFetch = errors.New("cannot fetch initial baseline")
var errWorkspace = errors.New("cannot verify managed workspace")

func (d dispatcher) workspaceEnv(ctx context.Context, t store.Task, purpose, path string, env []string, fetch func(string, string) error) ([]string, error) {
	if purpose == "review" {
		return env, nil
	}
	tree := d.tree(t.Issue)
	rev := workspace.Revision{SHA: t.HeadSHA, Branch: t.Branch}
	if purpose == "implement" {
		rev = workspace.Revision{SHA: t.BaselineSHA}
		prepared, err := tree.FetchBaseline(ctx, rev.SHA, func(dir, ref string) error {
			if err := fetch(dir, ref); err != nil {
				// RunFetch reports a completed failure only after checking
				// the tree. A raw exit status provides no such guarantee.
				var exit *exec.ExitError
				interrupted := ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
				if interrupted || errors.As(err, &exit) {
					return errors.Join(errBaselineFetch, agent.ErrTerminationUnconfirmed)
				}
				return errors.Join(errBaselineFetch, err)
			}
			return nil
		})
		if errors.Is(err, errBaselineFetch) {
			return nil, err
		}
		if err != nil || prepared != path {
			return nil, errWorkspace
		}
	} else if purpose != "repair" {
		return nil, errWorkspace
	}
	bare, admin, err := tree.CoderDirectories(ctx, path, rev)
	if err != nil {
		return nil, errWorkspace
	}
	return append(env, "BATONIC_MANAGED_GIT_DIR="+bare, "BATONIC_CODER_GIT_DIR="+admin), nil
}

// GitHub needs read-only access to fetch the baseline before a prompt.
// Release write credentials only for a reserved turn of the original run.
func (d dispatcher) runAccess(ctx context.Context, t store.Task) (allowed, write bool) {
	if !d.registered(ctx) || !d.authorized(ctx, t) || !d.currentRevision(ctx, t) {
		return false, false
	}
	now, err := d.db.Task(ctx, d.p.ID, t.Issue)
	if err != nil || now.ID != t.ID || now.RunID != t.RunID || now.Phase != t.Phase || now.PullRequest != t.PullRequest || now.HeadSHA != t.HeadSHA || now.Paused || now.Cancelled {
		return false, false
	}
	return true, now.Turns > 0
}

// A repair may reply after pushing its own clean descendant. No other
// change to the remote head authorizes another write.
func (d dispatcher) currentRevision(ctx context.Context, t store.Task) bool {
	if t.PullRequest == 0 {
		base, err := d.source.BranchSHA(ctx, d.p.Repository, t.Target)
		return err == nil && base == t.BaselineSHA
	}
	var r platform.Revision
	var err error
	if d.lab != nil {
		// Avoid entering the approval session from its own write guard.
		p := labPull(t)
		if t.Phase == "Repairing" {
			p.HeadSHA, err = d.source.BranchSHA(ctx, d.p.Repository, t.Branch)
			if err != nil {
				return false
			}
		}
		r, _, err = d.lab.Revision(ctx, p, t.Issue, d.p.ReviewerID)
	} else {
		r, err = d.revision(ctx, t)
	}
	if err != nil || r.Conflict || r.Closed || r.Merged || r.BaseSHA != t.BaselineSHA || strings.EqualFold(r.IssueState, "closed") {
		return false
	}
	if r.HeadSHA == t.HeadSHA {
		return true
	}
	if t.Phase != "Repairing" {
		return false
	}
	tree := d.tree(t.Issue)
	local, err := tree.Inspect(ctx, t.BaselineSHA)
	return err == nil && local.Branch == t.Branch && local.SHA == r.HeadSHA && tree.Advances(ctx, t.HeadSHA, local.SHA)
}
