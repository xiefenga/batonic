package github

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	keyring "github.com/xiefenga/batonic/internal/credential"
	"github.com/xiefenga/batonic/internal/workspace"
)

const exampleSandbox = "example/batonic-sandbox"

// TestSandboxAttribution is an explicitly opted-in live test. The default
// suite never accesses a credential store or the network. On interruption
// use observe with the logged branch. Never replay a write on that branch.
func TestSandboxAttribution(t *testing.T) {
	mode := os.Getenv("BATONIC_SANDBOX_MODE")
	if mode == "" || mode == "expiry" {
		t.Skip("requires an explicit GitHub sandbox run")
	}
	repo := os.Getenv("BATONIC_SANDBOX_REPO")
	branch := os.Getenv("BATONIC_SANDBOX_BRANCH")
	if !sandboxAllowed(mode, repo, branch) {
		t.Fatal("expected the dedicated sandbox and either create without a branch or observe with the previously logged branch")
	}
	if mode == "create" {
		branch = "batonic-identity-" + strings.ToLower(rand.Text())
	}
	t.Logf("BATONIC_SANDBOX_BRANCH=%s", branch)
	owner, _, _ := strings.Cut(repo, "/")
	ownerID := sandboxID(t, "OWNER_ID")
	email := os.Getenv("BATONIC_SANDBOX_OWNER_EMAIL")
	if email != fmt.Sprintf("%d+%s@users.noreply.github.com", ownerID, owner) && email != owner+"@users.noreply.github.com" {
		t.Fatal("expected the sandbox owner's GitHub noreply address")
	}
	if actual, err := LookupOwner(t.Context(), owner); err != nil || actual != ownerID {
		t.Fatal("could not confirm the sandbox owner", err)
	}
	coder := sandboxRole(t, repo, ownerID, Coder)
	reviewer := sandboxRole(t, repo, ownerID, Reviewer)
	if coder.binding.RepositoryID != sandboxID(t, "REPOSITORY_ID") || coder.binding.BotID == reviewer.binding.BotID || coder.binding.RepositoryID != reviewer.binding.RepositoryID || coder.base != reviewer.base || branch == coder.base {
		t.Fatal("expected distinct roles on one repository and a non-default test branch")
	}

	dir := t.TempDir()
	ref := "refs/heads/" + branch
	if mode == "create" {
		coder.git(t, dir, "clone", "--no-tags", "--single-branch", "--branch", coder.base, "https://github.com/"+repo+".git", ".")
	} else {
		coder.git(t, dir, "clone", "--no-tags", "--single-branch", "--branch", branch, "https://github.com/"+repo+".git", ".")
	}
	reviewer.git(t, dir, "ls-remote", "--exit-code", "origin", "refs/heads/"+coder.base)
	stdout, err := reviewer.command(t, dir, "git", "push", "--dry-run", "origin", "HEAD:"+ref).CombinedOutput()
	if err == nil || !strings.Contains(string(stdout), "403") {
		t.Fatal("reviewer push dry-run did not return HTTP 403; no write attempted")
	}
	t.Log("Reviewer push dry-run denied with HTTP 403")
	tree := workspace.Tree{Repository: dir, Root: t.TempDir(), ProjectID: coder.binding.RepositoryID, Issue: 1, Role: workspace.Coding}
	path, err := tree.Prepare(t.Context(), workspace.Revision{SHA: coder.git(t, dir, "rev-parse", "HEAD")})
	if err != nil {
		t.Fatal(err)
	}
	file := branch + ".txt"
	if mode == "create" {
		coder.publish(t, path, branch, file)
	}
	first, second := coder.checkHistory(t, path, file)
	coder.checkRemote(t, path, branch, first, second)
}

func sandboxAllowed(mode, repo, branch string) bool {
	name, err := repoName(repo)
	if err != nil || !strings.HasPrefix(name, "batonic-") || !strings.HasSuffix(name, "-sandbox") {
		return false
	}
	valid, _ := regexp.MatchString(`^batonic-identity-[a-z2-7]{26,}$`, branch)
	return mode == "create" && branch == "" || mode == "observe" && valid
}

func TestSandboxGuard(t *testing.T) {
	branch := "batonic-identity-" + strings.ToLower(rand.Text())
	if !sandboxAllowed("create", exampleSandbox, "") || !sandboxAllowed("observe", exampleSandbox, branch) {
		t.Fatal("valid test inputs rejected")
	}
	for _, args := range [][3]string{{"create", "example/batonic", ""}, {"create", exampleSandbox, branch}, {"observe", exampleSandbox, "main"}, {"observe", exampleSandbox, ""}, {"", exampleSandbox, ""}} {
		if sandboxAllowed(args[0], args[1], args[2]) {
			t.Fatal("unsafe sandbox input accepted")
		}
	}
}

func sandboxID(t *testing.T, key string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(os.Getenv("BATONIC_SANDBOX_"+key), 10, 64)
	if err != nil || n <= 0 {
		t.Fatalf("set BATONIC_SANDBOX_%s to a positive ID", key)
	}
	return n
}

type sandboxClient struct {
	env             *ProcessEnv
	tokens          *TokenSource
	binding         Binding
	base, bot, repo string
}

func sandboxRole(t *testing.T, repo string, ownerID int64, role Role) sandboxClient {
	t.Helper()
	ctx := t.Context()
	app := App{Host: "github.com", OwnerID: ownerID, AppID: sandboxID(t, strings.ToUpper(string(role))+"_APP_ID"), Role: role}
	pem, err := (keyring.Key{Host: app.Host, OwnerID: ownerID, AppID: app.AppID, Role: string(role)}).Get()
	if err != nil {
		t.Fatal(role, err)
	}
	defer clear(pem)
	app, err = LookupApp(ctx, ownerID, app.AppID, role, pem)
	if err != nil {
		t.Fatal(role, err)
	}
	b, err := VerifyInstallation(ctx, app, pem, repo)
	if err != nil {
		t.Fatal(role, err)
	}
	tokens, err := NewTokenSource(b, pem)
	if err != nil {
		t.Fatal(err)
	}
	base, err := tokens.DefaultBranch(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	identity := ProcessIdentity{Binding: b, Repository: repo, BotLogin: app.BotLogin,
		OwnerName: os.Getenv("BATONIC_SANDBOX_OWNER_NAME"), OwnerEmail: os.Getenv("BATONIC_SANDBOX_OWNER_EMAIL")}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env, err := identity.Start(ctx, exe, sandboxEnvironment(), tokens)
	if err != nil {
		t.Fatal(role, err)
	}
	t.Cleanup(func() {
		if err := env.Close(); err != nil {
			t.Error(err)
		}
	})
	t.Logf("%s verified bot ID %d, installation %d and repository %d", role, b.BotID, b.InstallationID, b.RepositoryID)
	return sandboxClient{env, tokens, b, base, app.BotLogin, repo}
}

func (s sandboxClient) command(t *testing.T, dir, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(t.Context(), filepath.Join(s.env.dir, toolName(name)), args...)
	cmd.Dir, cmd.Env = dir, s.env.Env
	return cmd
}

func (s sandboxClient) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	data, err := s.command(t, dir, "git", args...).Output()
	if err != nil {
		t.Fatalf("%s git %s failed; verify the remote state before retrying", s.binding.Role, args[0])
	}
	return strings.TrimSpace(string(data))
}

func (s sandboxClient) api(t *testing.T, dir, path string, result any, args ...string) {
	t.Helper()
	cmd := s.command(t, dir, "gh", append([]string{"api", "repos/" + s.repo + "/" + path}, args...)...)
	data, err := cmd.Output()
	if err != nil || json.Unmarshal(data, result) != nil {
		t.Fatalf("managed gh api %s failed; do not retry writes", path)
	}
}

func (s sandboxClient) publish(t *testing.T, path, branch, file string) {
	t.Helper()
	ref := "refs/heads/" + branch
	if refs := s.git(t, path, "ls-remote", "origin", ref); refs != "" {
		t.Fatal("expected an unused branch")
	}
	s.git(t, path, "checkout", "-b", branch)
	for i, contents := range []string{"first\nsecond\n", "first\nrepaired\n"} {
		flags := os.O_WRONLY | os.O_TRUNC
		if i == 0 {
			flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
		}
		f, err := os.OpenFile(filepath.Join(path, file), flags, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString(contents)
		if closeErr := f.Close(); err != nil || closeErr != nil {
			t.Fatal("could not write sandbox fixture")
		}
		s.git(t, path, "add", "--", file)
		message := []string{"test(sandbox): add two attribution lines", "fix(sandbox): repair the second attribution line"}[i]
		s.git(t, path, "commit", "--no-gpg-sign", "-m", message)
		t.Logf("revision %d %s", i+1, s.git(t, path, "rev-parse", "HEAD"))
		if i == 0 {
			// An empty lease requires the remote ref to be absent, even if a
			// concurrent writer created it after the ls-remote check.
			s.git(t, path, "push", "--force-with-lease="+ref+":", "origin", "HEAD:"+ref)
			var pr struct{ Number int }
			s.api(t, path, "pulls", &pr, "-X", "POST", "-f", "title=test(sandbox): verify Batonic attribution", "-f", "body=Two-commit identity validation. Leave open for inspection.", "-f", "head="+branch, "-f", "base="+s.base)
			if pr.Number <= 0 {
				t.Fatal("ambiguous pull request creation")
			}
			t.Logf("created sandbox PR #%d", pr.Number)
		} else {
			s.git(t, path, "push", "origin", "HEAD:"+ref)
		}
	}
}

func (s sandboxClient) checkHistory(t *testing.T, path, file string) (string, string) {
	t.Helper()
	first, second := s.git(t, path, "rev-parse", "HEAD^"), s.git(t, path, "rev-parse", "HEAD")
	if s.git(t, path, "show", first+":"+file) != "first\nsecond" || s.git(t, path, "show", second+":"+file) != "first\nrepaired" {
		t.Fatal("two-line repair mismatch")
	}
	log := s.git(t, path, "log", "--format=fuller", "-2")
	owner := os.Getenv("BATONIC_SANDBOX_OWNER_NAME")
	email := os.Getenv("BATONIC_SANDBOX_OWNER_EMAIL")
	if strings.Count(log, "Author:     "+owner+" <"+email+">") != 2 || strings.Count(log, fmt.Sprintf("Commit:     %s <%d+%s@users.noreply.github.com>", s.bot, s.binding.BotID, s.bot)) != 2 {
		t.Fatal("unexpected Git author or committer")
	}
	lines := strings.Split(s.git(t, path, "blame", "--", file), "\n")
	if len(lines) != 2 {
		t.Fatal("expected two blame lines")
	}
	for i, sha := range []string{first, second} {
		fields := strings.Fields(lines[i])
		if len(fields) == 0 || !strings.HasPrefix(sha, fields[0]) || !strings.Contains(lines[i], "("+owner+" ") {
			t.Fatalf("unexpected blame on line %d", i+1)
		}
	}
	t.Log("Git author, committer, default blame and second-line-only repair verified")
	return first, second
}

type sandboxPull struct {
	Number     int
	User       actor
	Head, Base struct {
		Ref, SHA string
		Repo     struct{ ID int64 }
	}
}

type sandboxActivity struct {
	Before, After, Ref string
	Kind               string `json:"activity_type"`
	PushType           string `json:"push_type"`
	Actor, Pusher      actor
}

func (s sandboxClient) checkRemote(t *testing.T, path, branch, first, second string) {
	t.Helper()
	for _, sha := range []string{first, second} {
		var result struct {
			SHA               string
			Author, Committer actor
			Commit            struct {
				Author, Committer struct{ Email string }
				Verification      struct {
					Verified bool
					Reason   string
				}
			}
		}
		s.api(t, path, "commits/"+sha, &result)
		if result.SHA != sha || result.Author.ID != s.binding.OwnerID || result.Committer.ID != s.binding.BotID ||
			result.Commit.Author.Email != os.Getenv("BATONIC_SANDBOX_OWNER_EMAIL") ||
			result.Commit.Committer.Email != fmt.Sprintf("%d+%s@users.noreply.github.com", s.binding.BotID, s.bot) {
			t.Fatal("unexpected GitHub account or email mapping")
		}
		if result.Commit.Verification.Verified || result.Commit.Verification.Reason != "unsigned" {
			t.Fatal("expected an explicitly unsigned commit")
		}
		t.Logf("%s linked author %d committer %d, unsigned", sha, result.Author.ID, result.Committer.ID)
	}
	// Only repeat read-only observations while GitHub indexes the push.
	owner, _, _ := strings.Cut(s.repo, "/")
	for attempt := 0; attempt < 12; attempt++ {
		var pulls []sandboxPull
		s.api(t, path, "pulls?state=all&head="+owner+":"+branch, &pulls)
		if len(pulls) > 1 {
			t.Fatal("ambiguous pull request")
		}
		var events []sandboxActivity
		s.api(t, path, "activity?ref="+branch+"&per_page=100", &events)
		if len(pulls) == 1 && pulls[0].Head.SHA == second && attributed(events, branch, first, second, s.binding.BotID) {
			pr := pulls[0]
			if pr.Number <= 0 || pr.User.ID != s.binding.BotID || pr.Head.Ref != branch || pr.Base.Ref != s.base ||
				pr.Head.Repo.ID != s.binding.RepositoryID || pr.Base.Repo.ID != s.binding.RepositoryID {
				t.Fatal("wrong PR author, ref or repository")
			}
			t.Logf("PR #%d author %d. Branch creation and repair pusher %d confirmed by repository activity.", pr.Number, pr.User.ID, s.binding.BotID)
			return
		}
		select {
		case <-t.Context().Done():
			t.Fatal("sandbox observation cancelled")
		case <-time.After(5 * time.Second):
		}
	}
	t.Fatal("missing PR or pusher evidence; repeat observe only")
}

func attributed(events []sandboxActivity, branch, first, second string, botID int64) bool {
	var created, pushed bool
	for _, e := range events {
		if strings.TrimPrefix(e.Ref, "refs/heads/") != branch {
			continue
		}
		actorID := e.Actor.ID
		if actorID == 0 {
			actorID = e.Pusher.ID
		}
		if actorID != botID || (e.Pusher.ID != 0 && e.Pusher.ID != botID) {
			return false
		}
		switch e.After {
		case first:
			created = e.Kind == "branch_creation" || (e.Kind == "" && e.PushType != "" && e.Before == strings.Repeat("0", 40))
		case second:
			pushed = e.Before == first && (e.Kind == "push" || (e.Kind == "" && e.PushType == "normal"))
		}
	}
	return created && pushed
}

func TestSandboxActivity(t *testing.T) {
	events := []sandboxActivity{
		{Ref: "refs/heads/topic", Kind: "push", Actor: actor{ID: 3}, Before: "a", After: "b"},
		{Ref: "refs/heads/topic", Kind: "branch_creation", Actor: actor{ID: 3}, After: "a"},
	}
	if !attributed(events, "topic", "a", "b", 3) || attributed(events[:1], "topic", "a", "b", 3) || attributed(events, "other", "a", "b", 3) {
		t.Fatal("expected both branch events on the requested ref")
	}
	events[0].Actor.ID = 9
	if attributed(events, "topic", "a", "b", 3) {
		t.Fatal("accepted mismatched pusher")
	}
}

// Pass only paths and network settings needed by the Git tools.
func sandboxEnvironment() []string {
	var env []string
	for _, pair := range os.Environ() {
		key, _, _ := strings.Cut(pair, "=")
		switch strings.ToUpper(key) {
		case "PATH", "SYSTEMROOT", "TEMP", "TMP", "TMPDIR", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY":
			env = append(env, pair)
		}
	}
	return env
}

// TestSandboxExpiry only reads repository metadata. Keep one source per
// role alive across actual expiry, with a separate read-only polling grant.
func TestSandboxExpiry(t *testing.T) {
	if os.Getenv("BATONIC_SANDBOX_MODE") != "expiry" {
		t.Skip("requires an explicit hour-long sandbox check")
	}
	repo := os.Getenv("BATONIC_SANDBOX_REPO")
	if !sandboxAllowed("create", repo, "") {
		t.Fatal("expected a dedicated sandbox")
	}
	ownerID, repoID := sandboxID(t, "OWNER_ID"), sandboxID(t, "REPOSITORY_ID")
	for _, role := range []Role{Coder, Reviewer} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			s := sandboxRole(t, repo, ownerID, role)
			if s.binding.RepositoryID != repoID {
				t.Fatal("repository mismatch")
			}
			ctx := t.Context()
			first, err := s.tokens.Token(ctx)
			if err != nil {
				t.Fatal(err)
			}
			old := s.tokens.agent.expires
			poll := s.tokens.poller.expires
			until := old
			if poll.After(until) {
				until = poll
			}
			select {
			case <-ctx.Done():
				t.Fatal("expiry check interrupted")
			case <-time.After(time.Until(until.Add(2 * time.Second))):
			}
			next, err := s.tokens.Token(ctx)
			if err != nil || first == next || !s.tokens.agent.expires.After(old) {
				t.Fatal("agent token renewal failed")
			}
			if _, err := s.tokens.DefaultBranch(ctx, repo); err != nil || !s.tokens.poller.expires.After(poll) {
				t.Fatal("polling token renewal failed")
			}
		})
	}
}
