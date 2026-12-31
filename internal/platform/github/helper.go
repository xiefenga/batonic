package github

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// RunHelper handles Batonic's private Git, gh and askpass entry points.
// Other invocations proceed to the normal CLI. A failed helper never retries
// using a personal account or prints credentials in a diagnostic.
func RunHelper() (handled bool, code int) {
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	if name != "git" && name != "gh" && name != "batonic-askpass" {
		return false, 0
	}
	if os.Getenv("BATONIC_AUTH_KEY") == "" || os.Getenv("GH_HOST") != "github.com" || os.Getenv("GH_REPO") == "" {
		return true, 1
	}
	args := os.Args[1:]
	switch name {
	case "git":
		return true, invoke(os.Getenv("BATONIC_GIT"), args, "")
	case "gh":
		if !allowedGH(args, os.Getenv("GH_REPO")) {
			if len(args) > 1 && args[0] == "api" && ghScope(args) == "write" && strings.Contains(strings.Join(args[1:], " "), "/reviews") {
				requestToken("rejected")
			}
			return true, 1
		}
		token := requestToken(ghScope(args))
		if token != "" {
			return true, invoke(os.Getenv("BATONIC_GH"), args, token)
		}
	case "batonic-askpass":
		if len(args) == 1 {
			response := askpass(args[0], os.Getenv("GH_REPO"))
			if response != "" {
				if _, err := io.WriteString(os.Stdout, response+"\n"); err == nil {
					return true, 0
				}
			}
		}
	}
	return true, 1
}

func invoke(exe string, args []string, token string) int {
	if !filepath.IsAbs(exe) {
		return 1
	}
	cmd := exec.CommandContext(context.Background(), exe, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Keep the agent's native home intact while isolating ~/.netrc and
	// personal tool settings for Git and gh.
	home := filepath.Dir(os.Getenv("GIT_ASKPASS"))
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "CURL_HOME="+home)
	if token != "" {
		cmd.Env = append(cmd.Env, "GH_TOKEN="+token)
	} else {
		// Git localizes credential prompts. Keep askpass matching deterministic.
		cmd.Env = append(cmd.Env, "LC_ALL=C")
	}
	if err := cmd.Run(); err != nil {
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() > 0 {
			return cmd.ProcessState.ExitCode()
		}
		return 1
	}
	return 0
}

// Use Git's complete credential context. A password prompt with a different
// login, protocol, host or repository must never receive the bot token.
func askpass(prompt, repo string) string {
	for _, path := range []string{repo, repo + ".git"} {
		switch strings.TrimSpace(prompt) {
		case "Username for 'https://github.com/" + path + "':":
			return "x-access-token"
		case "Password for 'https://x-access-token@github.com/" + path + "':":
			return requestToken("read")
		}
	}
	return ""
}

// Only downgrade credentials. An unrecognized mutation given a read token
// cannot publish a verdict, even if gh interprets its arguments differently.
func ghScope(args []string) string {
	switch args[0] {
	case "pr":
		if args[1] == "review" || args[1] == "comment" {
			return "write"
		}
	case "api":
		if args[1] == "graphql" {
			return "read"
		}
		scope := "read"
		for i, arg := range args[1:] {
			if (arg == "-X" || arg == "--method") && i+2 < len(args) && args[i+2] == "GET" || arg == "-XGET" || arg == "--method=GET" {
				return "read"
			}
			for _, flag := range []string{"-X", "--method", "-f", "-F", "--field", "--raw-field", "--input"} {
				if strings.HasPrefix(arg, flag) {
					scope = "write"
				}
			}
		}
		return scope
	}
	return "read"
}

func requestToken(scope string) string {
	addr := os.Getenv("BATONIC_AUTH_ADDR")
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("X-Batonic-Scope", scope)
	req.Header.Set("X-Batonic-Repo", os.Getenv("GH_REPO"))
	req.Header.Set("Authorization", "Bearer "+os.Getenv("BATONIC_AUTH_KEY"))
	client := http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 8193))
	if err != nil || len(data) > 8192 || strings.ContainsAny(string(data), "\x00 \t\r\n") {
		return ""
	}
	return string(data)
}

// Limit the managed gh entry point to collaboration commands. GH_REPO sets
// their default destination. A repository-scoped installation token remains
// the actual authorization boundary, including for GraphQL queries.
func allowedGH(args []string, repo string) bool {
	if len(args) < 2 {
		return false
	}
	switch args[0] {
	case "api":
		endpoint := strings.TrimPrefix(args[1], "/")
		if endpoint != "graphql" && !repoPath(endpoint, "repos/"+repo) && !repoPath(endpoint, "repos/{owner}/{repo}") {
			return false
		}
	case "pr":
		if args[1] == "merge" {
			return false
		}
	case "run", "issue":
	default:
		return false
	}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-R" || arg == "--repo":
			i++
			if i == len(args) || args[i] != repo {
				return false
			}
		case strings.HasPrefix(arg, "--repo="):
			if arg != "--repo="+repo {
				return false
			}
		case strings.HasPrefix(arg, "-R"):
			if arg != "-R"+repo {
				return false
			}
		case strings.HasPrefix(arg, "--hostname"):
			return false
		case strings.Contains(arg, "://"):
			if !repoPath(arg, "https://github.com/"+repo) {
				return false
			}
		}
	}
	return true
}

func repoPath(value, prefix string) bool {
	return (value == prefix || strings.HasPrefix(value, prefix+"/")) && !strings.ContainsAny(value, "\\%") && !strings.Contains(value, "/..")
}
