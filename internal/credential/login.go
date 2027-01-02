package credential

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

// LoginToken reads the selected host's CLI login without environment token overrides.
func LoginToken(ctx context.Context, tool, host string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := []string{"auth", "token", "--hostname", host}
	if tool == "glab" {
		args = []string{"config", "get", "token", "--host", host}
	}
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Dir = os.TempDir()
	for _, v := range os.Environ() {
		k, _, _ := strings.Cut(v, "=")
		switch strings.ToUpper(k) {
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GITLAB_TOKEN", "GLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN", "GITLAB_HOST", "GH_HOST", "CI_JOB_TOKEN":
			continue
		}
		cmd.Env = append(cmd.Env, v)
	}
	raw, err := cmd.Output()
	defer clear(raw)
	token := strings.TrimSpace(string(raw))
	if err != nil || token == "" || len(token) > 4096 || strings.ContainsAny(token, " \t\r\n\x00") {
		return "", errors.New("check the registered CLI login for this host")
	}
	return token, nil
}
