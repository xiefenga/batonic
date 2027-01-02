package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/workspace"
)

// Use the test executable as both Batonic's helpers and a stand-in gh.
func TestMain(m *testing.M) {
	if os.Getenv("BATONIC_TEST_UNMANAGED_GH") == "1" {
		// A missing token would let gh select the personal keyring.
		if os.Getenv("GH_TOKEN") != "batonic-disabled" {
			os.Exit(1)
		}
		fmt.Println("disabled")
		os.Exit(0)
	}
	if handled, code := RunHelper(); handled {
		os.Exit(code)
	}
	if os.Getenv("BATONIC_TEST_GH") == "1" {
		token := os.Getenv("GH_TOKEN")
		if token == "" || strings.Contains(strings.Join(os.Args, " "), token) {
			os.Exit(1)
		}
		fmt.Println(os.Getenv("GH_HOST"), os.Getenv("GH_REPO"), token)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type rotatingCredentials struct {
	role  string
	count atomic.Int32
	fail  atomic.Bool
}

func (r *rotatingCredentials) Token(ctx context.Context) (string, error) {
	if r.fail.Load() {
		return "", errors.New("synthetic-secret")
	}
	return fmt.Sprintf("synthetic-%s-%d", r.role, r.count.Add(1)), ctx.Err()
}

func testIdentity() ProcessIdentity {
	return ProcessIdentity{
		Binding: testBinding(Coder), Repository: "sample/fixture",
		OwnerName: "Test Owner", OwnerEmail: "owner@example.org",
		BotLogin: "test-coder[bot]",
	}
}

func startProcess(t *testing.T, ctx context.Context, id ProcessIdentity) (*ProcessEnv, *rotatingCredentials) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	base := append(os.Environ(), "GH_TOKEN=personal-secret", "GH_HOST=example.org", "GITHUB_TOKEN=personal-secret", "GIT_AUTHOR_NAME=personal-secret", "GIT_CONFIG_COUNT=9", "SSH_AUTH_SOCK=personal-secret", "HTTPS_PROXY=http://proxy.invalid", "GORACE=atexit_sleep_ms=0")
	source := &rotatingCredentials{role: string(id.Binding.Role)}
	env, err := id.start(ctx, exe, git, exe, base, source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, item := range env.Env {
		if strings.Contains(item, "personal-secret") || strings.HasPrefix(item, "GH_TOKEN=") && item != "GH_TOKEN=batonic-disabled" {
			t.Fatal("personal credentials leaked")
		}
	}
	if !strings.Contains(strings.Join(env.Env, "\n"), "HTTPS_PROXY=http://proxy.invalid") {
		t.Fatal("proxy lost")
	}
	return env, source
}

func tool(t *testing.T, env *ProcessEnv, dir, input, name string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join(env.dir, toolName(name)), args...)
	cmd.Dir = dir
	cmd.Env = append(env.Env, "BATONIC_TEST_GH=1")
	// When tests run under Batonic, the Git found on PATH is itself a
	// helper. Use that helper once with the fixture's isolated settings.
	if dir := os.Getenv("BATONIC_TOOLS"); name == "git" && dir != "" && os.Getenv("BATONIC_GIT") != "" {
		managed := filepath.Join(dir, toolName("git"))
		if found, err := exec.LookPath("git"); err == nil && found == managed {
			cmd.Path = managed
			cmd.Env = append(cmd.Env, "BATONIC_GIT="+os.Getenv("BATONIC_GIT"))
		}
	}
	cmd.Stdin = strings.NewReader(input)
	b, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(b)), err
}

func TestCredentialIsolation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	id := testIdentity()
	env, source := startProcess(t, ctx, id)
	dir := t.TempDir()
	if _, err := tool(t, env, dir, "", "git", "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	// A developer's repository-local helper must not supply a fallback.
	if _, err := tool(t, env, dir, "", "git", "config", "--local", "credential.helper", "!echo username=personal; echo password=personal"); err != nil {
		t.Fatal(err)
	}
	credential := "url=https://github.com/sample/fixture.git\n\n"
	out, err := tool(t, env, dir, credential, "git", "credential", "fill")
	if err != nil || !strings.Contains(out, "username=x-access-token") || !strings.Contains(out, "password=synthetic-Coder-1") {
		t.Fatalf("Git credential: %q %v", out, err)
	}
	for i := 2; i <= 3; i++ {
		out, err := tool(t, env, dir, "", "gh", "pr", "view")
		if err != nil || out != fmt.Sprintf("github.com sample/fixture synthetic-Coder-%d", i) {
			t.Fatalf("gh credential: %q %v", out, err)
		}
	}
	id.Binding = testBinding(Reviewer)
	reviewer, _ := startProcess(t, t.Context(), id)
	if env.dir == reviewer.dir || strings.Contains(strings.Join(reviewer.Env, "\n"), "GIT_AUTHOR_NAME=") {
		t.Fatal("shared identity")
	}
	out, err = tool(t, reviewer, dir, "", "gh", "api", "repos/sample/fixture/pulls")
	if err != nil || out != "github.com sample/fixture synthetic-Reviewer-1" {
		t.Fatalf("review: %q %v", out, err)
	}

	for _, url := range []string{"https://other.example/sample/fixture.git", "https://github.com/sample/other", "https://github.com/sample/fixture.git/other", "http://github.com/sample/fixture.git"} {
		out, err := tool(t, env, dir, "url="+url+"\n\n", "git", "credential", "fill")
		if err == nil || strings.Contains(out, "synthetic-") {
			t.Fatalf("accepted wrong URL: %s", url)
		}
	}
	for _, args := range [][]string{
		{"auth", "token"}, {"pr", "merge"}, {"pr", "view", "-R", "sample/other"},
		{"api", "repos/sample/other"}, {"api", "repos/sample/fixture/../other"},
		{"api", "graphql", "--hostname", "other.example"},
	} {
		if _, err := tool(t, env, dir, "", "gh", args...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, item := range []string{"GH_HOST=other.example", "GH_REPO=sample/other", "BATONIC_AUTH_KEY=wrong"} {
		bad := &ProcessEnv{Env: append(env.Env, item), dir: env.dir}
		if _, err := tool(t, bad, dir, "", "gh", "pr", "view"); err == nil {
			t.Fatal("accepted mismatched credential request")
		}
	}
	if source.count.Load() != 3 {
		t.Fatal("requested token for a different host or repository")
	}
	source.fail.Store(true)
	if out, err := tool(t, env, dir, "", "gh", "pr", "view"); err == nil || strings.Contains(out, "synthetic-secret") {
		t.Fatalf("unredacted error or fallback: %q", out)
	}
	source.fail.Store(false)
	cancel()
	if _, err := tool(t, env, dir, credential, "git", "credential", "fill"); err == nil {
		t.Fatal("Git obtained token after cancellation")
	}
	if _, err := tool(t, env, dir, "", "gh", "pr", "view"); err == nil {
		t.Fatal("gh obtained token after cancellation")
	}
	if source.count.Load() != 3 {
		t.Fatal("renewed after cancellation")
	}
}

func TestManagedAttribution(t *testing.T) {
	id := testIdentity()
	checkManagedAttribution(t, id, "test-coder[bot] <3+test-coder[bot]@users.noreply.github.com>")
}
func TestPersonalAttribution(t *testing.T) {
	id := testIdentity()
	id.Binding = Binding{Personal: true, Host: "github.com", OwnerID: 7, BotID: 7, Role: Coder, RepositoryID: 5}
	id.BotLogin = "owner"
	checkManagedAttribution(t, id, "owner <7+owner@users.noreply.github.com>")
}

func checkManagedAttribution(t *testing.T, id ProcessIdentity, committer string) {
	t.Helper()
	env, _ := startProcess(t, t.Context(), id)
	dir := t.TempDir()
	git := func(path string, args ...string) string {
		t.Helper()
		out, err := tool(t, env, path, "", "git", args...)
		if err != nil {
			t.Fatalf("git %v: %q %v", args, out, err)
		}
		return out
	}
	git(dir, "init", "-b", "main")
	git(dir, "remote", "add", "origin", "https://github.com/sample/fixture.git")
	git(dir, "commit", "--allow-empty", "-m", "base")
	before := git(dir, "config", "--local", "--list")
	rev := workspace.Revision{SHA: git(dir, "rev-parse", "HEAD")}
	tree := workspace.Tree{Root: t.TempDir(), Repository: dir, ProjectID: 1, Issue: 42, Role: workspace.Coding}
	path, err := tree.Prepare(t.Context(), rev)
	if err != nil {
		t.Fatal(err)
	}
	git(path, "checkout", "-b", "topic")
	for i, contents := range []string{"first\nsecond\n", "first\nrepaired\n"} {
		if err := os.WriteFile(filepath.Join(path, "attribution.txt"), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		git(path, "add", "attribution.txt")
		git(path, "commit", "-m", fmt.Sprintf("revision %d", i))
	}
	log := git(path, "log", "--format=fuller", "-2")
	if strings.Count(log, "Author:     "+id.OwnerName+" <"+id.OwnerEmail+">") != 2 ||
		strings.Count(log, "Commit:     "+committer) != 2 {
		t.Fatalf("unexpected identities: %s", log)
	}
	blame := git(path, "blame", "attribution.txt")
	lines := strings.Split(blame, "\n")
	if len(lines) != 2 || strings.Count(blame, id.OwnerName) != 2 || strings.Fields(lines[0])[0] == strings.Fields(lines[1])[0] {
		t.Fatalf("unexpected blame: %s", blame)
	}
	if git(dir, "config", "--local", "--list") != before || git(dir, "rev-parse", "HEAD") != rev.SHA || git(dir, "status", "--porcelain") != "" {
		t.Fatal("user checkout or shared Git settings changed")
	}
}

func TestVerifyProcessIdentity(t *testing.T) {
	id := testIdentity()
	tokens, err := NewTokenSource(id.Binding, testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	tokens.poller = credential{token: "read-only", expires: time.Now().Add(time.Hour)}
	tokens.api = mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/sample/fixture":
			_, _ = fmt.Fprint(w, `{"id":5,"full_name":"sample/fixture","default_branch":"main"}`)
		case "/repos/sample/other":
			_, _ = fmt.Fprint(w, `{"id":5,"full_name":"sample/fixture","default_branch":"main"}`)
		case "/users/test-coder[bot]":
			_, _ = fmt.Fprint(w, `{"id":3,"type":"Bot","login":"test-coder[bot]"}`)
		case "/users/other[bot]":
			_, _ = fmt.Fprint(w, `{"id":9,"type":"Bot","login":"other[bot]"}`)
		default:
			t.Fatalf("unexpected API path %s", r.URL.Path)
		}
	})
	if err := id.verify(t.Context(), tokens); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*ProcessIdentity){
		func(p *ProcessIdentity) { p.Binding.Host = "other.example" },
		func(p *ProcessIdentity) { p.Binding.Role = Reviewer },
		func(p *ProcessIdentity) { p.Binding.RepositoryID++ },
		func(p *ProcessIdentity) { p.Repository = "sample/other" },
		func(p *ProcessIdentity) { p.BotLogin = "other[bot]" },
	} {
		bad := id
		change(&bad)
		if err := bad.verify(t.Context(), tokens); err == nil {
			t.Fatalf("accepted mismatch %+v", bad)
		}
	}
}

func TestHelperCleanupWhileParentRuns(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := linkHelper(exe, filepath.Join(dir, toolName("batonic-askpass"))); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
}

func TestUnwrappedGHCannotSelectPersonalKeyring(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	standin := filepath.Join(bin, toolName("gh"))
	if err := linkHelper(exe, standin); err != nil {
		t.Fatal(err)
	}
	for _, role := range []Role{Coder, Reviewer} {
		id := testIdentity()
		id.Binding = testBinding(role)
		id.BotLogin = "test-" + strings.ToLower(string(role)) + "[bot]"
		env, source := startProcess(t, t.Context(), id)
		// Model a login shell putting the unmanaged gh first.
		path := bin + string(os.PathListSeparator) + env.dir
		t.Setenv("PATH", path)
		cmd := exec.CommandContext(t.Context(), "gh", "api", "graphql")
		cmd.Env = append(env.Env, "PATH="+path, "BATONIC_TEST_UNMANAGED_GH=1")
		out, err := cmd.Output()
		if err != nil || cmd.Path != standin || strings.TrimSpace(string(out)) != "disabled" || source.count.Load() != 0 {
			t.Fatalf("%s: unwrapped gh did not fail closed: %v", role, err)
		}
		got, err := tool(t, env, bin, "", "gh", "api", "graphql")
		if err != nil || got != "github.com sample/fixture synthetic-"+string(role)+"-1" {
			t.Fatalf("%s: wrong managed credential: %v", role, err)
		}
	}
}

func TestScopedBaselineFetch(t *testing.T) {
	ctx := t.Context()
	id := testIdentity()
	env, _ := startProcess(t, ctx, id)
	remote, checkout := t.TempDir(), t.TempDir()
	run := func(dir string, args ...string) string {
		out, err := tool(t, env, dir, "", "git", args...)
		if err != nil {
			t.Fatal(args[0], err)
		}
		return out
	}
	run(checkout, "init", "-b", "main")
	run(checkout, "commit", "--allow-empty", "-m", "developer checkout")
	original := run(checkout, "show-ref")
	run(remote, "init", "-b", "main")
	run(remote, "commit", "--allow-empty", "-m", "first")
	base := run(remote, "rev-parse", "HEAD")
	// Redirect just the fixture URL to a local upload-pack. The real Fetch
	// invocation must select the registered HTTPS URL and exact branch.
	fixture := &ProcessEnv{dir: env.dir, Env: append(slices.Clone(env.Env),
		"GIT_ALLOW_PROTOCOL=file", "GIT_CONFIG_COUNT=7",
		"GIT_CONFIG_KEY_6=url."+filepath.ToSlash(remote)+".insteadOf",
		"GIT_CONFIG_VALUE_6=https://github.com/"+id.Repository+".git")}
	if dir := os.Getenv("BATONIC_TOOLS"); dir != "" && os.Getenv("BATONIC_GIT") != "" {
		fixture.dir = dir
		fixture.Env = append(fixture.Env, "BATONIC_GIT="+os.Getenv("BATONIC_GIT"))
	}
	tree := workspace.ManagedTree(t.TempDir(), 1, 42, 7, "github.com", id.Repository)
	fetch := func(dir, ref string) error {
		if dir != tree.Repository {
			t.Fatal("wrong fetch destination")
		}
		return fixture.Fetch(ctx, dir, id.Repository, "main", ref)
	}
	if _, err := tree.FetchBaseline(ctx, base, fetch); err != nil {
		t.Fatal(err)
	}
	run(remote, "commit", "--allow-empty", "-m", "second")
	tree.Issue++
	if _, err := tree.FetchBaseline(ctx, base, fetch); err == nil {
		t.Fatal("accepted cached stale baseline")
	}
	if _, err := tree.FetchBaseline(ctx, run(remote, "rev-parse", "HEAD"), fetch); err != nil {
		t.Fatal(err)
	}
	if run(checkout, "show-ref") != original || run(checkout, "branch", "--list") != "* main" || run(remote, "branch", "--list") != "* main" {
		t.Fatal("changed developer refs")
	}
	main := run(remote, "rev-parse", "refs/heads/main")
	// The daemon's PATH must never select the push transport. A missing
	// helper must fail even when the system Git could complete the push.
	missing := &ProcessEnv{dir: t.TempDir(), Env: fixture.Env}
	sha := run(checkout, "rev-parse", "HEAD")
	if err := missing.Push(ctx, checkout, id.Repository, "topic", sha); err == nil {
		t.Fatal("push bypassed missing helper")
	}
	t.Setenv("PATH", t.TempDir())
	if err := fixture.Push(ctx, checkout, id.Repository, "topic", sha); err != nil {
		t.Fatal(err)
	}
	if run(remote, "rev-parse", "refs/heads/topic") != sha {
		t.Fatal("wrong sync commit")
	}
	if run(remote, "rev-parse", "refs/heads/main") != main || run(checkout, "show-ref") != original {
		t.Fatal("sync changed target or developer refs")
	}
}

func TestCredentialGuard(t *testing.T) {
	var allow atomic.Bool
	id := testIdentity()
	id.AllowToken = func(context.Context) bool { return allow.Load() }
	env, _ := startProcess(t, t.Context(), id)
	dir := t.TempDir()
	for _, ok := range []bool{false, true, false} {
		allow.Store(ok)
		for _, args := range [][]string{{"gh", "api", "repos/sample/fixture/pulls"}, {"batonic-askpass", "Password for 'https://x-access-token@github.com/sample/fixture.git':"}} {
			out, err := tool(t, env, dir, "", args[0], args[1:]...)
			if (err == nil) != ok || strings.Contains(out, "synthetic-") != ok {
				t.Fatalf("unexpected credential release for %s, allowed=%v", args[0], ok)
			}
		}
	}
}

func (r *rotatingCredentials) PollingToken(ctx context.Context) (string, error) {
	return "synthetic-read-only", ctx.Err()
}

func TestRunCredentialScope(t *testing.T) {
	id := testIdentity()
	var stage atomic.Int32
	id.Authorize = func(context.Context) (bool, bool) {
		n := stage.Load()
		return n < 2, n == 1
	}
	env, source := startProcess(t, t.Context(), id)
	dir := t.TempDir()
	for i, want := range []string{"synthetic-read-only", "synthetic-Coder-1", ""} {
		stage.Store(int32(i))
		out, err := tool(t, env, dir, "", "gh", "pr", "view")
		if (err != nil) != (want == "") || !strings.HasSuffix(out, want) {
			t.Fatal(i, out, err)
		}
	}
	if source.count.Load() != 1 {
		t.Fatal("unexpected write token")
	}
}

func TestReviewerSubmissionScope(t *testing.T) {
	id := testIdentity()
	id.Binding = testBinding(Reviewer)
	var attempts, releases atomic.Int32
	id.Submission = func(context.Context) func(context.Context) bool {
		attempts.Add(1)
		return func(context.Context) bool { return releases.Add(1) == 1 }
	}
	env, source := startProcess(t, t.Context(), id)
	dir := t.TempDir()
	for _, args := range [][]string{{"pr", "view"}, {"api", "repos/sample/fixture/pulls", "-X", "GET", "-F", "per_page=50"}, {"api", "graphql", "-f", "query={viewer{login}}"}, {"api", "repos/sample/fixture/pulls/7/reviews"}} {
		if out, err := tool(t, env, dir, "", "gh", args...); err != nil || !strings.HasSuffix(out, "synthetic-read-only") {
			t.Fatal(out, err)
		}
	}
	if attempts.Load() != 0 {
		t.Fatal("reads counted as submissions")
	}
	endpoint := "repos/sample/fixture/pulls/7/reviews"
	if _, err := tool(t, env, dir, "", "gh", "api", "-X", "POST", endpoint); err == nil || attempts.Load() != 1 || releases.Load() != 0 {
		t.Fatal("missed local rejection")
	}
	source.fail.Store(true)
	if _, err := tool(t, env, dir, "", "gh", "api", endpoint, "-f", "event=APPROVE"); err == nil || attempts.Load() != 2 || releases.Load() != 0 {
		t.Fatal("failed token issue")
	}
	source.fail.Store(false)
	for i := 0; i < 2; i++ {
		_, err := tool(t, env, dir, "", "gh", "api", endpoint, "-f", "event=APPROVE")
		if (err == nil) != (i == 0) {
			t.Fatal("incorrect write release", i, err)
		}
	}
}
