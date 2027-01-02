package github

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
)

// ProcessIdentity holds a verified repository and the role's Git attribution.
// Repository is the full owner/name. Only the Coder needs author and committer.
type ProcessIdentity struct {
	Binding               Binding
	Repository, BotLogin  string
	OwnerName, OwnerEmail string
	// Submission records a rejected attempt or a possible Reviewer write.
	Submission func(context.Context) func(context.Context) bool
	// AllowToken revalidates follow-up work before every credential release.
	AllowToken func(context.Context) bool
	// Authorize rechecks the run before releasing a managed credential.
	Authorize func(context.Context) (allowed, write bool)
}

type tokenProvider interface {
	Token(context.Context) (string, error)
	PollingToken(context.Context) (string, error)
}

// ProcessEnv owns the private helper directory and credential endpoint for
// one agent run. Never log Env. Cancel the context to cut off token issuance,
// then call Close after reaping the agent and all its children.
type ProcessEnv struct {
	Env    []string
	dir    string
	server *http.Server
	cancel context.CancelFunc
}

// String omits private credentials and process environment.
func (p *ProcessEnv) String() string { return "managed GitHub environment (redacted)" }

// GoString omits private credentials and process environment.
func (p *ProcessEnv) GoString() string { return p.String() }

// Start isolates Git and gh for one managed process and its descendants.
// Pass the Batonic executable and the approved agent environment.
func (id ProcessIdentity) Start(ctx context.Context, executable string, baseEnv []string, tokens *TokenSource) (*ProcessEnv, error) {
	if err := id.verify(ctx, tokens); err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return nil, ctx.Err()
		}
		return nil, errors.Join(agent.ErrAuthentication, err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, errors.New("install Git before starting an agent")
	}
	gh, err := exec.LookPath("gh")
	if err != nil {
		return nil, errors.New("install the GitHub CLI before starting an agent")
	}
	return id.start(ctx, executable, git, gh, baseEnv, tokens)
}

func (id ProcessIdentity) verify(ctx context.Context, tokens *TokenSource) error {
	if tokens == nil || id.Binding != tokens.binding {
		return errors.New("process identity does not match the registered GitHub App")
	}
	if _, err := tokens.DefaultBranch(ctx, id.Repository); err != nil {
		return err
	}
	if id.Binding.Personal {
		if id.BotLogin != tokens.personalLogin {
			return errors.New("GitHub login changed")
		}
		return nil
	}
	slug, ok := strings.CutSuffix(id.BotLogin, "[bot]")
	if !ok || slug == "" {
		return errors.New("specify a registered GitHub App bot login")
	}
	bot, err := tokens.api.bot(ctx, slug)
	if err != nil {
		return err
	}
	if bot.ID != id.Binding.BotID {
		return errors.New("bot login does not match the registered GitHub App")
	}
	return nil
}

func (id ProcessIdentity) start(ctx context.Context, executable, git, gh string, baseEnv []string, tokens tokenProvider) (*ProcessEnv, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id.Binding.Role == Coder {
		for _, field := range []string{id.OwnerName, id.OwnerEmail, id.BotLogin} {
			if strings.TrimSpace(field) == "" || strings.ContainsAny(field, "\r\n\x00<>") {
				return nil, errors.New("verify the Git author and Coder committer identities")
			}
		}
	}
	for _, tool := range []string{executable, git, gh} {
		if !filepath.IsAbs(tool) {
			return nil, errors.New("expected absolute paths to Batonic, Git and gh")
		}
	}

	dir, err := os.MkdirTemp("", "batonic-github-")
	if err != nil {
		return nil, err
	}
	env := id.environment(dir, git, gh, baseEnv)
	for _, name := range []string{"git", "gh", "batonic-askpass"} {
		if err := linkHelper(executable, filepath.Join(dir, toolName(name))); err != nil {
			_ = os.RemoveAll(dir)
			return nil, err
		}
	}
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	key := rand.Text()
	server := &http.Server{
		ReadTimeout: 5 * time.Second, WriteTimeout: 45 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/" || r.Header.Get("X-Batonic-Repo") != id.Repository ||
				subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+key)) != 1 ||
				r.Context().Err() != nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			scope := r.Header.Get("X-Batonic-Scope")
			if scope == "rejected" {
				if id.Submission != nil {
					id.Submission(r.Context())
				}
				w.WriteHeader(http.StatusForbidden)
				return
			}
			issue := tokens.Token
			write := true
			if id.Authorize != nil {
				var allowed bool
				allowed, write = id.Authorize(r.Context())
				if !allowed {
					w.WriteHeader(http.StatusForbidden)
					return
				}
			}
			if !write || id.Submission != nil && scope == "read" {
				issue = tokens.PollingToken
			}
			var release func(context.Context) bool
			if write && id.Submission != nil && scope != "read" {
				release = id.Submission(r.Context())
				if release == nil {
					w.WriteHeader(http.StatusForbidden)
					return
				}
			}
			token, err := issue(r.Context())
			if err != nil || r.Context().Err() != nil || token == "" || strings.ContainsAny(token, "\x00 \t\r\n") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if write && id.AllowToken != nil && !id.AllowToken(r.Context()) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if release != nil && !release(r.Context()) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			_, _ = io.WriteString(w, token)
		}),
	}
	go func() { _ = server.Serve(listener) }()
	env = append(env, "BATONIC_AUTH_ADDR="+listener.Addr().String(), "BATONIC_AUTH_KEY="+key)
	return &ProcessEnv{Env: env, dir: dir, server: server, cancel: cancel}, nil
}

// Close stops credentials and removes the private helpers. Call it only after
// the agent has stopped so PATH cannot fall back to an unwrapped executable.
func (p *ProcessEnv) Close() error {
	p.cancel()
	return errors.Join(p.server.Close(), os.RemoveAll(p.dir))
}

func toolName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func linkHelper(executable, dest string) error {
	// Windows keeps links to a running image locked, including links to
	// the parent binary that is still responsible for cleanup.
	if runtime.GOOS != "windows" && os.Link(executable, dest) == nil {
		return nil
	}
	// Temporary files may be on a different volume from the installation.
	src, err := os.Open(executable)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	return errors.Join(err, dst.Close())
}

func (id ProcessIdentity) environment(dir, git, gh string, base []string) []string {
	var env []string
	var path string
	for _, item := range base {
		k, v, _ := strings.Cut(item, "=")
		k = strings.ToUpper(k)
		switch {
		case k == "PATH":
			path = v
		case strings.HasPrefix(k, "GIT_"), strings.HasPrefix(k, "GH_"), strings.HasPrefix(k, "GITHUB_"),
			strings.HasPrefix(k, "SSH_"), strings.HasPrefix(k, "BATONIC_"), k == "EMAIL":
			continue
		default:
			env = append(env, item)
		}
	}
	if path != "" {
		path = string(os.PathListSeparator) + path
	}
	env = append(env,
		// A login shell can reorder PATH. A bare gh must fail authentication
		// instead of looking up the user's account in the system keyring.
		"GH_TOKEN=batonic-disabled", "BATONIC_TOOLS="+dir, "BATONIC_BOT_LOGIN="+id.BotLogin,
		"PATH="+dir+path, "BATONIC_GIT="+git, "BATONIC_GH="+gh,
		"GH_HOST="+id.Binding.Host, "GH_REPO="+id.Repository, "GH_PROMPT_DISABLED=1", "GH_CONFIG_DIR="+filepath.Join(dir, "gh-config"),
		"GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=https", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+filepath.Join(dir, "gitconfig"), "GIT_ASKPASS="+filepath.Join(dir, toolName("batonic-askpass")))
	settings := []string{"credential.helper=", "credential.useHttpPath=true", "user.name=", "user.email=", "http.extraHeader=", "http.followRedirects=false"}
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(settings)))
	for i, setting := range settings {
		k, v, _ := strings.Cut(setting, "=")
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, k), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, v))
	}
	if id.Binding.Role == Coder {
		env = append(env, "GIT_AUTHOR_NAME="+id.OwnerName, "GIT_AUTHOR_EMAIL="+id.OwnerEmail,
			"GIT_COMMITTER_NAME="+id.BotLogin, fmt.Sprintf("GIT_COMMITTER_EMAIL=%d+%s@users.noreply.github.com", id.Binding.BotID, id.BotLogin))
	}
	return env
}

// Fetch downloads the target objects via the isolated Git helper. The caller
// prepares the detached tree using a separately verified full commit ID.
func (p *ProcessEnv) Fetch(ctx context.Context, dir, repo, target, ref string) error {
	if _, err := repoName(repo); err != nil {
		return err
	}
	if !regexp.MustCompile(`^refs/batonic/baselines/[1-9][0-9]*$`).MatchString(ref) || strings.ContainsAny(target, ":*") || target == "" {
		return errors.New("invalid baseline refspec")
	}
	cmd := exec.CommandContext(ctx, filepath.Join(p.dir, toolName("git")), "-c", "core.hooksPath=/dev/null",
		"fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--no-auto-maintenance",
		"https://github.com/"+repo+".git", "refs/heads/"+target+":"+ref)
	cmd.Dir = dir
	cmd.Env = p.Env
	return agent.RunFetch(cmd)
}

// Push publishes one verified commit through the isolated Git helper.
func (p *ProcessEnv) Push(ctx context.Context, dir, repo, branch, sha string) error {
	if _, err := repoName(repo); err != nil {
		return err
	}
	if !regexp.MustCompile("^[0-9a-f]{40}$").MatchString(sha) || branch == "" || strings.ContainsAny(branch, ":*") {
		return errors.New("invalid sync refspec")
	}
	cmd := exec.CommandContext(ctx, filepath.Join(p.dir, toolName("git")), "-c", "core.hooksPath=/dev/null",
		"push", "--no-follow-tags", "--recurse-submodules=no", "https://github.com/"+repo+".git", sha+":refs/heads/"+branch)
	cmd.Dir, cmd.Env = dir, p.Env
	return agent.RunFetch(cmd)
}
