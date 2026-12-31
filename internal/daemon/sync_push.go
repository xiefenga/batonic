package daemon

import (
	"context"
	"os"
	"os/exec"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workspace"
)

// Keep the write transport private to the supervisor. Push the verified
// object ID with a single non-forced refspec, without hooks or extra tags.
func (d dispatcher) pushCommit(ctx context.Context, t store.Task, sha string, allow func(context.Context) bool) error {
	if workspace.CheckRemoteProxies(ctx, t.Workspace) != nil || t.Branch == t.Target {
		return errWorkspace
	}
	var values []string
	remote := "https://github.com/" + d.p.Repository + ".git"
	if d.lab != nil {
		p := d.lab.project
		token, err := p.Token("Coder").Get()
		if err != nil {
			return err
		}
		env, err := p.Binding("Coder").ManagedProcess(ctx, token, p.AuthorName, p.AuthorEmail, environment(nil), gitlab.RunScope{Purpose: "repair", PullRequest: t.PullRequest, Authorize: allow})
		if err != nil {
			return err
		}
		defer func() { _ = env.Close() }()
		values = env.Env
		remote = p.Host + "/" + p.Repository + ".git"
	} else {
		if d.registration == nil {
			return errRevoked
		}
		id, tokens, _, err := identity(*d.registration, github.Coder)
		if err != nil {
			return err
		}
		id.AllowToken = allow
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		env, err := id.Start(ctx, exe, environment(nil), tokens)
		if err != nil {
			return err
		}
		defer func() { _ = env.Close() }()
		values = env.Env
	}
	cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "push", "--no-follow-tags", "--recurse-submodules=no", remote, sha+":refs/heads/"+t.Branch)
	cmd.Env, cmd.Dir = values, t.Workspace
	return agent.RunFetch(cmd)
}
