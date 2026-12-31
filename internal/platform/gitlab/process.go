package gitlab

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/credential"
	"github.com/xiefenga/batonic/internal/workspace"
)

// ProcessEnv owns the private home for one role. Never log Env.
type ProcessEnv struct {
	Env    []string
	dir    string
	server *http.Server
	run    *RunScope
	remote string
}

// String redacts credentials from diagnostics.
func (p ProcessEnv) String() string { return "managed GitLab environment (redacted)" }

// GoString redacts credentials from diagnostics.
func (p ProcessEnv) GoString() string { return p.String() }

// Close removes private tool state after the process tree exits.
func (p *ProcessEnv) Close() error {
	clear(p.Env)
	return errors.Join(p.server.Close(), os.RemoveAll(p.dir))
}

// Start checks the managed worktree before loading the role credential,
// verifying its identity and creating an isolated Git and glab environment.
func (b Binding) Start(ctx context.Context, dir string, key credential.GitLabToken, name, email string, base []string) (*ProcessEnv, error) {
	client, err := b.client()
	if err != nil {
		return nil, err
	}
	return b.start(ctx, client, dir, key, name, email, base)
}

func (b Binding) start(ctx context.Context, client *http.Client, dir string, key credential.GitLabToken, name, email string, base []string) (*ProcessEnv, error) {
	if !b.ValidOrigin() || key.AllowHTTP != b.AllowHTTP || key.Host != b.Host || key.ProjectID != b.ProjectID || key.OwnerID != b.OwnerID || key.Role != b.Role || key.BotID != b.Bot.ID {
		return nil, errors.New("GitLab credential binding mismatch")
	}
	if err := workspace.CheckRemoteProxies(ctx, dir); err != nil {
		return nil, err
	}
	token, err := key.Get()
	if err != nil {
		return nil, err
	}
	current, warnings, err := b.verify(ctx, client, b.Role, token)
	if err != nil {
		return nil, err
	}
	if current != b || len(warnings) != 0 {
		return nil, errors.New("verify GitLab identity and default branch protection before starting a run")
	}
	return b.environment(ctx, token, name, email, base, client.Transport)
}

// Git runs shell credential helpers through its own shell, including on Windows.
// Match the complete credential context and never interpolate tokens into argv.
const credentialHelper = `!f() {
 [ "$1" = get ] || exit 0
 protocol= host= path= username=
 while IFS='=' read -r key value; do
   case "$key" in
     protocol) protocol=$value ;;
     host) host=$value ;;
     path) path=$value ;;
     username) username=$value ;;
   esac
 done
 if [ "$protocol://$host" = "$GITLAB_URI" ] &&
    { [ "$path" = "$BATONIC_REPOSITORY" ] || [ "$path" = "$BATONIC_REPOSITORY.git" ]; } &&
    [ "${username:-$BATONIC_BOT_LOGIN}" = "$BATONIC_BOT_LOGIN" ] && [ -n "$BATONIC_GITLAB_TOKEN" ]; then
   printf 'username=%s\npassword=%s\n' "$BATONIC_BOT_LOGIN" "$BATONIC_GITLAB_TOKEN"
 else
   echo quit=true
 fi
}; f`

func (b Binding) environment(ctx context.Context, token, name, email string, base []string, transport http.RoundTripper) (*ProcessEnv, error) {
	return b.process(ctx, token, name, email, base, transport, nil)
}

// RunScope binds managed writes to one foreground run and its assigned MR.
// Only an implementation may start without a pull request.
type RunScope struct {
	Purpose     string
	PullRequest int64
	Review      *ReviewSession
	Authorize   func(context.Context) bool
	Submission  func(context.Context) func(context.Context) bool
	Discussion  func(context.Context, [32]byte) func(blocking bool)
}

func (run RunScope) valid(b Binding, token string) bool {
	if run.Authorize == nil {
		return false
	}
	switch run.Purpose {
	case "implement":
		return b.Role == "Coder" && run.PullRequest == 0 && run.Review == nil
	case "repair":
		return b.Role == "Coder" && run.PullRequest > 0 && run.Review == nil
	case "review":
		s := run.Review
		return b.Role == "Reviewer" && run.PullRequest > 0 && s != nil && s.pull.Number == run.PullRequest &&
			s.reviewer == b.Bot.ID && s.token == token && s.reader.binding.Project == b.Project && s.reader.binding.ProjectID == b.ProjectID
	default:
		return false
	}
}

// ManagedProcess verifies the registered role and keeps the project token
// inside the local transport, including during the initial bare fetch.
func (b Binding) ManagedProcess(ctx context.Context, token, name, email string, base []string, run RunScope) (*ProcessEnv, error) {
	if !run.valid(b, token) {
		return nil, errReview
	}
	client, err := b.client()
	if err != nil {
		return nil, err
	}
	current, warnings, err := b.verify(ctx, client, b.Role, token)
	if err != nil || current != b || len(warnings) > 0 {
		return nil, errors.New("verify GitLab role and branch protection")
	}
	return b.process(ctx, token, name, email, base, client.Transport, &run)
}

func (b Binding) process(ctx context.Context, token, name, email string, base []string, transport http.RoundTripper, run *RunScope) (*ProcessEnv, error) {
	managed := run != nil
	if !b.ValidRepository() || token == "" || (b.Role != "Coder" && b.Role != "Reviewer") {
		return nil, errors.New("invalid GitLab role or origin")
	}
	origin, _ := url.Parse(b.Host)
	if b.Role == "Coder" {
		for _, value := range []string{name, email, b.Bot.Name, b.Bot.Email} {
			if strings.TrimSpace(value) == "" || strings.ContainsAny(value, "<>\x00\r\n") {
				return nil, errors.New("verify GitLab commit identities")
			}
		}
	}
	dir, err := os.MkdirTemp("", "batonic-gitlab-")
	if err != nil {
		return nil, err
	}
	protocol := origin.Scheme
	if managed || b.CAPEM != "" {
		protocol = "batonic"
		if err := os.WriteFile(filepath.Join(dir, "git-remote-batonic"), []byte(gitRemote), 0700); err != nil {
			_ = os.RemoveAll(dir)
			return nil, errors.New("cannot prepare private GitLab transport")
		}
	}
	var env []string
	for _, item := range base {
		k, _, _ := strings.Cut(item, "=")
		switch strings.ToUpper(k) {
		case "CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR":
			// Only the global agent configuration may supply persistent session paths.
			if managed {
				env = append(env, item)
			}
		case "PATH", "SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT", "TEMP", "TMP", "TMPDIR", "LANG", "LC_ALL":
			if (managed || b.CAPEM != "") && strings.EqualFold(k, "PATH") {
				item = "PATH=" + dir + string(os.PathListSeparator) + item[len("PATH="):]
			}
			env = append(env, item)
		}
	}
	env = append(env, "HOME="+dir, "USERPROFILE="+dir, "CURL_HOME="+dir, "XDG_CONFIG_HOME="+dir,
		"GITLAB_HOST="+origin.Host, "GITLAB_URI="+b.Host, "BATONIC_ROLE="+b.Role, "BATONIC_BOT_ID="+strconv.FormatInt(b.Bot.ID, 10), "GLAB_PROMPT_DISABLED=1",
		"BATONIC_BOT_LOGIN="+b.Bot.Username, "BATONIC_REPOSITORY="+b.Repository,
		"GIT_CONFIG_GLOBAL="+filepath.Join(dir, "gitconfig"), "GIT_CONFIG_NOSYSTEM=1", "GIT_ALLOW_PROTOCOL="+protocol, "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS="+filepath.Join(dir, "disabled"))
	settings := [][2]string{
		{"credential.helper", ""}, {"credential.useHttpPath", "true"}, {"credential.helper", credentialHelper},
		{"http.sslVerify", "true"}, {"http.proxy", ""}, {"http.extraHeader", ""}, {"http.followRedirects", "false"}, {"user.name", ""}, {"user.email", ""},
	}
	// Git prefers a longer matching URL over a later generic HTTP setting.
	// Match every accepted spelling, including Git's trailing slash.
	for _, suffix := range []string{"", "/", ".git", ".git/"} {
		prefix := "http." + b.Host + "/" + b.Repository + suffix + "."
		settings = append(settings, [2]string{prefix + "sslVerify", "true"}, [2]string{prefix + "proxy", ""}, [2]string{prefix + "extraHeader", ""}, [2]string{prefix + "followRedirects", "false"})
	}
	if !managed {
		env = append(env, "BATONIC_GITLAB_TOKEN="+token)
	}
	p := &ProcessEnv{dir: dir, run: run, remote: b.Host + "/" + b.Repository + ".git"}
	gitSecret := rand.Text()
	if err := p.configureProxy(ctx, origin, b, token, gitSecret, transport); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	if managed || b.CAPEM != "" {
		local := "http://" + p.server.Addr + "/git"
		env = append(env, "BATONIC_GIT_ENDPOINT="+local)
		repo := b.Host + "/" + b.Repository
		settings = append(settings, [2]string{"url.batonic::" + repo + ".insteadOf", repo},
			[2]string{"http." + local + ".proxy", ""}, [2]string{"http." + local + ".followRedirects", "false"}, [2]string{"http." + local + ".extraHeader", ""},
			[2]string{"http." + local + ".extraHeader", "X-Batonic-Git: " + gitSecret})
	}
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(settings)))
	for i, pair := range settings {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, pair[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, pair[1]))
	}
	if b.Role == "Coder" {
		env = append(env, "GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email, "GIT_COMMITTER_NAME="+b.Bot.Name, "GIT_COMMITTER_EMAIL="+b.Bot.Email)
	}
	p.Env = append(p.Env, env...)
	return p, nil
}

// Git normalizes default ports and matches HTTP configuration by path prefix.
// Check the original URL in a private remote helper before giving Git access
// to the fixed loopback endpoint. Only the proxy holds the project CA.
const gitRemote = `#!/bin/sh
repo="$GITLAB_URI/$BATONIC_REPOSITORY"
case "$2" in
  "$repo"|"$repo/"|"$repo.git"|"$repo.git/") ;;
  *) exit 1 ;;
esac
export GIT_ALLOW_PROTOCOL=http
exec git-remote-http batonic "$BATONIC_GIT_ENDPOINT"
`

// Fetch pins one target through the Coder's private smart HTTP transport.
func (p *ProcessEnv) Fetch(ctx context.Context, dir, target, ref string) error {
	if p.run == nil || (p.run.Purpose != "implement" && p.run.Purpose != "repair") || !regexp.MustCompile(`^refs/batonic/baselines/[1-9][0-9]*$`).MatchString(ref) || target == "" || strings.ContainsAny(target, ":*") {
		return errors.New("invalid GitLab fetch")
	}
	cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--no-auto-maintenance", p.remote, "refs/heads/"+target+":"+ref)
	cmd.Dir, cmd.Env = dir, p.Env
	return agent.RunFetch(cmd)
}
