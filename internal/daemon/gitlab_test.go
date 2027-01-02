package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workflow"
	"github.com/zalando/go-keyring"
)

// GitLab and the ACP peer are local fixtures. Each pass reopens the database,
// credentials, transport, reader and dispatcher, including after approval.
type labFixture struct {
	failApproval, checking                         bool
	mergeConflict, conflictDuringCI                bool
	mu                                             sync.Mutex
	t                                              *testing.T
	remote, base, previous, head, finding          string
	approved, merged, reply, pushedOnly, pendingCI bool
	recoverReview, conflict, revoke, revoked       bool
	noteBody                                       string
	ownerNote, earlierOwnerNote                    bool
	revocation                                     string
	revokedReads                                   int
	approvals, withdrawals, ciReads, failReads     int
	discussions                                    int
}

func (f *labFixture) blocker(line string) string {
	return fmt.Sprintf(`{"id":"thread%s","notes":[{"id":%s,"author":{"id":3},"system":false,"resolvable":true,"resolved":false,"position":{"head_sha":"%s","new_line":%s},"body":"Blocking: bug on line %s"}]}`, line, line, f.finding, line, line)
}

func (f *labFixture) optionalNote() string {
	return `{"id":"thread","notes":[{"id":10,"author":{"id":3},"system":false,"resolvable":true,"resolved":false,"position":{"head_sha":"` + f.finding + `"},"body":"Optional: simplify this"}]}`
}

func (f *labFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/team/sub/demo.git/") {
		user, token, _ := r.BasicAuth()
		if user != "project_41_bot_2" || token != "fixture-Coder" {
			f.t.Error("wrong baseline identity")
			w.WriteHeader(403)
			return
		}
		service := "upload-pack"
		if strings.Contains(r.RequestURI, "git-receive-pack") {
			service = "receive-pack"
		}
		args := []string{service, "--stateless-rpc"}
		if r.Method == "GET" {
			w.Header().Set("Content-Type", "application/x-git-"+service+"-advertisement")
			line := "# service=git-" + service + "\n"
			_, _ = fmt.Fprintf(w, "%04x%s0000", len(line)+4, line)
			args = append(args, "--advertise-refs")
		} else {
			w.Header().Set("Content-Type", "application/x-git-"+service+"-result")
		}
		cmd := exec.CommandContext(r.Context(), "git", append(args, f.remote)...)
		cmd.Stdin, cmd.Stdout = r.Body, w
		if err := cmd.Run(); err != nil {
			f.t.Error(err)
		} else if f.revocation == "sync" && f.previous != "" && service == "receive-pack" && r.Method == "POST" {
			f.head = fixtureGit(r.Context(), f.t, f.remote, "rev-parse", "topic")
			f.previous = ""
		}
		return
	}
	role := strings.TrimPrefix(r.Header.Get("Private-Token"), "fixture-")
	id, scope := 2, "write_repository"
	if role == "Reviewer" {
		id, scope = 3, "read_repository"
	} else if role != "Coder" {
		f.t.Error("unexpected credential")
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v4/")
	w.Header().Set("Content-Type", "application/json")
	send := func(body string) { _, _ = io.WriteString(w, body) }
	issue := `{"id":100,"iid":42,"project_id":41,"state":"opened","title":"task","updated_at":"2026-12-01T12:00:00Z","assignees":[{"id":1,"username":"alex"}],"labels":["implement"]}`
	if f.revocation == "edit" && path == "projects/41/issues/42" {
		body := "before launch"
		if f.previous != "" {
			body = "new acceptance criteria"
		}
		issue = strings.Replace(issue, `"title":"task"`, `"title":"task","description":"`+body+`"`, 1)
	}
	if f.revoked && path == "projects/41/issues/42" {
		f.revokedReads++
		// The guard reads the issue twice. Recovery first checks authority.
		switch {
		case f.revocation == "sync-close" && f.revokedReads == 4, f.revocation == "close-reopen", f.revocation == "nested-close" && f.revokedReads == 2, f.revocation == "recovery-close" && f.revokedReads == 3:
			issue = strings.Replace(issue, "opened", "closed", 1)
		case f.revocation == "sync-label" && f.revokedReads == 4, f.revocation == "revoke", f.revocation == "label-503", f.revocation == "nested-label" && f.revokedReads == 2:
			issue = strings.Replace(issue, `"labels":["implement"]`, `"labels":[]`, 1)
		case f.revocation == "nested-assignee" && f.revokedReads == 2:
			issue = strings.Replace(issue, `"id":1,"username":"alex"`, `"id":9,"username":"other"`, 1)
		}
	}
	state := "opened"
	if f.merged {
		state = "merged"
	}
	mr := fmt.Sprintf(`{"id":73,"iid":7,"project_id":41,"source_project_id":41,"target_project_id":41,"source_branch":"topic","target_branch":"main","author":{"id":2},"sha":%q,"state":%q,"has_conflicts":%t,"merge_user":{"id":1,"username":"alex"}}`, f.head, state, f.mergeConflict || f.revocation == "sync" && f.previous != "")
	if f.checking {
		mr = `{"detailed_merge_status":"checking",` + mr[1:]
	}
	switch strings.TrimPrefix(path, "projects/41/") {
	case "projects/team/sub/demo", "projects/41":
		send(`{"id":41,"path_with_namespace":"team/sub/demo","http_url_to_repo":"http://internal.invalid/team/sub/demo.git","default_branch":"main","permissions":{"project_access":{"access_level":30}}}`)
	case "projects/team/sub/demo/repository/branches/main":
		send(`{"protected":true,"can_push":false,"developers_can_merge":false}`)
	case "user":
		send(fmt.Sprintf(`{"id":%d,"bot":true,"name":"alex Batonic %s","username":"project_41_bot_%d","state":"active","email":"bot%d@example.org"}`, id, role, id, id))
	case "users":
		if r.URL.Query().Get("humans") == "true" {
			send(`[{"id":1,"username":"alex","state":"active"}]`)
		} else {
			send(fmt.Sprintf(`[{"id":%d,"username":"project_41_bot_%d"}]`, id, id))
		}
	case "personal_access_tokens/self":
		send(fmt.Sprintf(`{"user_id":%d,"active":true,"scopes":["api","%s"]}`, id, scope))
	case "repository/merge_base":
		refs := r.URL.Query()["refs[]"]
		if len(refs) != 2 || refs[0] != f.previous || refs[1] != f.base || role != "Coder" {
			f.t.Error("incorrect merge base request")
			w.WriteHeader(400)
			return
		}
		if f.revocation == "fetch" {
			send(`{"id":"` + fixtureGit(r.Context(), f.t, f.remote, "merge-base", refs[0], refs[1]) + `"}`)
			return
		}
		send(fmt.Sprintf(`{"id":%q}`, f.previous))
	case "repository/branches/main":
		send(`{"name":"main","commit":{"id":"` + f.base + `"}}`)
	case "repository/branches/topic":
		send(`{"name":"topic","commit":{"id":"` + f.head + `"}}`)
	case "issues":
		send("[" + issue + "]")
	case "issues/42/links":
		send("[]")
	case "issues/42":
		send(issue)
	case "issues/42/notes":
		send(`[{"id":8,"system":true,"author":{"id":1},"body":"assigned to @alex","created_at":"2026-11-01T12:00:00Z"}]`)
	case "issues/42/resource_label_events":
		send(`[{"id":9,"resource_type":"Issue","resource_id":100,"user":{"id":1},"action":"add","label":{"name":"implement"},"created_at":"2026-11-01T12:00:00Z"}]`)
	case "members/all/1":
		send(`{"id":1,"access_level":30,"state":"active"}`)
	case "issues/42/closed_by", "issues/42/related_merge_requests", "merge_requests":
		if f.revoked && (f.revocation == "close-reopen" || f.revocation == "label-503") && strings.HasSuffix(path, "/closed_by") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == "POST" {
			if path != "projects/41/merge_requests" || role != "Coder" || f.head != "" {
				f.t.Error("unexpected MR creation")
			}
			send(`{"iid":7}`)
		} else if f.head == "" || f.pushedOnly {
			send("[]")
		} else {
			send("[" + mr + "]")
		}
	case "merge_requests/7/closes_issues":
		if f.revoked && f.revocation == "nested-label" {
			send("[]")
			return
		}
		send("[" + issue + "]")
	case "merge_requests/7":
		send(mr)
	case "merge_requests/7/approvals":
		if f.failApproval {
			f.failApproval = false
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if f.approved {
			send(`{"approved_by":[{"user":{"id":3}}]}`)
		} else {
			send(`{"approved":true,"approved_by":[]}`)
		}
	case "merge_requests/7/reviewers":
		if f.conflict {
			send(`[{"user":{"id":3},"state":"requested_changes"}]`)
			return
		}
		send("[]")
	case "merge_requests/7/unapprove":
		if role != "Reviewer" || !f.approved || r.Method != "POST" {
			f.t.Error("unexpected withdrawal")
		}
		f.withdrawals++
		f.approved = false
		if f.recoverReview {
			send(`{"user_has_approved":false,"user_can_approve":true,"approved":true,"approved_by":[]}`)
			return
		}
		send(mr)
	case "merge_requests/7/approve":
		if role != "Reviewer" || f.approved || r.Method != "POST" || r.URL.Query().Get("sha") != f.head {
			f.t.Error("unsafe approval")
		}
		f.approvals++
		f.approved = true
		if f.recoverReview {
			if f.approvals == 1 && f.revocation == "recover" {
				send(`{}`)
				return
			}
			send(`{"user_has_approved":true,"user_can_approve":false,"approved":true,"approved_by":[{"user":{"id":3}}]}`)
			return
		}
		send(mr)
	case "merge_requests/7/discussions":
		if r.Method == "POST" {
			if role != "Reviewer" {
				f.t.Error("wrong finding actor")
			}
			f.discussions++
			if f.revocation == "unknown-note" {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			f.finding = f.head
			if f.revocation == "blockers" {
				send(f.blocker(r.URL.Query().Get("line")))
				return
			}
			if f.revocation == "optional" {
				send(f.optionalNote())
				return
			}
			send("{}")
		} else if f.finding != "" && f.revocation == "blockers" {
			send("[" + f.blocker("12") + "," + f.blocker("35") + "]")
		} else if f.finding != "" && f.revocation == "optional" {
			send("[" + f.optionalNote() + "]")
		} else if f.earlierOwnerNote {
			notes := `{"id":10,"author":{"id":1},"system":false,"resolvable":false,"body":"Initial evidence"}`
			if f.ownerNote {
				notes += `,{"id":11,"author":{"id":1},"system":false,"resolvable":false,"body":"New evidence"}`
			}
			send(`[{"id":"owner","notes":[` + notes + `]}]`)
		} else if f.ownerNote {
			send(`[{"id":"result","notes":[{"id":11,"author":{"id":1},"system":false,"resolvable":false,"body":"Host tests passed` + f.noteBody + `"}]}]`)
		} else if f.finding == "" {
			send("[]")
		} else {
			send(`[{"id":"thread","notes":[{"id":10,"author":{"id":3},"system":false,"resolvable":true,"resolved":false,"position":{"head_sha":"` + f.finding + `"},"body":"Blocking: bug"}]}]`)
		}
	case "merge_requests/7/discussions/thread/notes":
		if f.head == "" {
			f.t.Error("implementation reply reached upstream")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if role != "Coder" || r.Method != "POST" || f.reply {
			f.t.Error("unexpected reply")
		}
		f.reply = true
		send("{}")
	case "pipelines":
		f.ciReads++
		if f.conflictDuringCI {
			f.mergeConflict = true
		}
		if f.failReads > 0 {
			f.failReads--
			w.WriteHeader(503)
			return
		}
		status := "failed"
		if f.pendingCI {
			status = "running"
		} else if f.reply {
			status = "success"
		}
		send(fmt.Sprintf(`[{"id":6,"project_id":41,"sha":%q,"ref":"topic","status":%q}]`, f.head, status))
	case "merge_requests/7/pipelines":
		send("[]")
	case "pipelines/6/jobs":
		send(`[{"id":5,"status":"failed","allow_failure":false,"failure_reason":"script_failure","pipeline":{"id":6,"sha":"` + f.head + `"}}]`)
	default:
		f.t.Errorf("unexpected API %s", path)
		w.WriteHeader(404)
	}
}

type labPeer struct {
	*gitlab.ProcessEnv
	f       *labFixture
	ref     agent.Reference
	task    store.Task
	purpose string
	approve bool
}

func (p *labPeer) Open(ctx context.Context, prior *agent.Reference, save func(context.Context, agent.Reference) error) (agent.Reference, error) {
	if p.task.RepairRounds > 0 && !p.f.recoverReview || p.purpose == "repair" {
		if prior == nil || !sameSession(*prior, p.ref) {
			p.f.t.Fatal("wrong resumed session")
		}
		return p.ref, nil
	}
	if prior != nil {
		p.f.t.Fatal("unexpected session")
	}
	return p.ref, save(ctx, p.ref)
}

func (p *labPeer) post(ctx context.Context, path string) error {
	if exe, err := exec.LookPath("glab"); err == nil {
		cmd := exec.CommandContext(ctx, exe, "api", "-X", "POST", "projects/41/merge_requests"+path)
		cmd.Dir, cmd.Env = p.ref.Workspace, p.Env
		return cmd.Run()
	}
	// Exercise the same private endpoint on builders without glab.
	values := map[string]string{}
	for _, item := range p.Env {
		k, v, _ := strings.Cut(item, "=")
		values[k] = v
	}
	data, err := os.ReadFile(filepath.Join(values["GLAB_CONFIG_DIR"], "config.yml"))
	if err != nil {
		return err
	}
	_, tail, _ := strings.Cut(string(data), `api_host: "`)
	addr, _, _ := strings.Cut(tail, `"`)
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/api/v4/projects/41/merge_requests"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Private-Token", values["GITLAB_TOKEN"])
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("response %d", res.StatusCode)
	}
	return nil
}

func (p *labPeer) Prompt(ctx context.Context, text string) (agent.Turn, error) {
	f, t := p.f, p.f.t
	if p.task.SyncTarget != "" {
		if !strings.Contains(text, "MR !7") || !strings.Contains(text, p.task.SyncTarget) || !strings.Contains(text, "failed checks") {
			t.Fatal(text)
		}
		if p.post(ctx, "/7/discussions/thread/notes") == nil {
			t.Fatal("sync agent had write access")
		}
		fixtureGit(ctx, t, p.ref.Workspace, "merge", "--no-edit", "--no-ff", p.task.SyncTarget)
		return agent.Turn{StopReason: "end_turn"}, nil
	}
	if !strings.Contains(text, "glab api") || strings.Contains(text, "GitHub") || strings.Contains(text, "fixture-") {
		t.Fatal("unsafe prompt")
	}
	if p.purpose != "implement" && (!strings.Contains(text, "MR !7") || !strings.Contains(text, p.task.HeadSHA)) {
		t.Fatal("missing MR revision")
	}
	switch p.purpose {
	case "implement", "repair":
		path := p.ref.Workspace
		if p.purpose == "implement" {
			if !strings.Contains(text, "Closes #42") {
				t.Fatal("missing closing link")
			}
			fixtureGit(ctx, t, path, "checkout", "-b", "topic")
		} else if !strings.Contains(text, "failed CI jobs together") {
			t.Fatal("missing combined repair")
		}
		run := func(args ...string) {
			cmd := exec.CommandContext(ctx, "git", args...)
			cmd.Dir, cmd.Env = path, p.Env
			if err := cmd.Run(); err != nil {
				t.Fatal(args[0], err)
			}
		}
		run("commit", "--allow-empty", "-m", p.purpose)
		if p.purpose == "implement" && f.revocation == "edit" {
			f.mu.Lock()
			f.previous = f.base
			f.mu.Unlock()
		}
		if p.purpose == "implement" && f.revocation == "advance" {
			f.mu.Lock()
			f.previous, f.base = f.base, strings.Repeat("b", 40)
			f.mu.Unlock()
		}
		run("push", osOrigin(p.Env)+"/team/sub/demo.git", "HEAD:refs/heads/topic")
		if got := fixtureGit(ctx, t, f.remote, "log", "-1", "--format=%an|%cn", "topic"); got != "Alex|alex Batonic Coder" {
			t.Fatal(got)
		}
		if p.purpose == "implement" {
			if p.post(ctx, "/7/discussions/thread/notes") == nil {
				t.Error("implementation permitted a discussion reply")
			}
			if err := p.post(ctx, ""); err != nil {
				t.Fatal(err)
			}
		}
		f.mu.Lock()
		f.head = fixtureGit(ctx, t, f.remote, "rev-parse", "topic")
		f.mu.Unlock()
		if p.purpose == "repair" {
			if p.post(ctx, "") == nil {
				t.Error("repair permitted another MR")
			}
			if p.post(ctx, "/70/discussions/thread/notes") == nil {
				t.Error("repair permitted a reply on another MR")
			}
			if err := p.post(ctx, "/7/discussions/thread/notes"); err != nil {
				t.Fatal(err)
			}
		}
	case "review":
		if f.revoke {
			for _, revoked := range []bool{true, false} {
				f.mu.Lock()
				f.revoked = revoked
				f.mu.Unlock()
				if p.post(ctx, "/7/approve?sha="+p.task.HeadSHA) == nil {
					t.Fatal("revoked review wrote to GitLab")
				}
			}
			return agent.Turn{StopReason: "end_turn"}, nil
		}
		if f.revocation == "blockers" {
			for _, line := range []string{"12", "35"} {
				path := "/7/discussions?line=" + line
				if err := p.post(ctx, path); err != nil {
					t.Fatal(err)
				}
				if p.post(ctx, path) == nil || p.post(ctx, "/7/approve?sha="+p.task.HeadSHA) == nil {
					t.Fatal("duplicate note or approval after blocker")
				}
			}
			return agent.Turn{StopReason: "end_turn"}, nil
		}
		if f.revocation == "optional" || f.revocation == "unknown-note" {
			err := p.post(ctx, "/7/discussions")
			if f.revocation == "unknown-note" {
				if err == nil || p.post(ctx, "/7/approve?sha="+p.task.HeadSHA) == nil {
					t.Fatal("uncertain note permitted approval")
				}
				return agent.Turn{StopReason: "end_turn"}, nil
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if f.revocation == "submission" && !strings.Contains(text, "outstanding submission") {
			if p.post(ctx, "/7/approve") == nil {
				t.Fatal("accepted unpinned approval")
			}
			return agent.Turn{StopReason: "end_turn"}, nil
		}
		if p.post(ctx, "/7/approve?sha="+strings.Repeat("a", 40)) == nil {
			t.Fatal("accepted stale approval")
		}
		path := "discussions"
		if p.task.RepairRounds > 0 || p.approve {
			path = "approve?sha=" + p.task.HeadSHA
		}
		err := p.post(ctx, "/7/"+path)
		f.mu.Lock()
		firstApproval := f.recoverReview && p.task.RepairRounds > 0 && f.approvals == 1
		f.mu.Unlock()
		if firstApproval && f.revocation != "recover" {
			if err != nil {
				t.Fatal(err)
			}
			if f.revocation == "approval-error" {
				return agent.Turn{}, errors.New("prompt failed after approval")
			}
			return agent.Turn{StopReason: "cancelled"}, nil
		}
		if firstApproval {
			if err == nil || p.post(ctx, "/7/"+path) == nil {
				t.Fatal("accepted ambiguous approval or retry")
			}
		} else if err != nil {
			t.Fatal(path, err)
		}
	}
	return agent.Turn{StopReason: "end_turn"}, nil
}

func offlineLabProject(t *testing.T, host string) store.GitLabProject {
	return store.GitLabProject{Path: t.TempDir(), Version: "test", ProjectID: 41, OwnerID: 1, AuthorName: "Alex", AuthorEmail: "alex@example.org",
		Project:  gitlab.Project{Host: host, Repository: "team/sub/demo", Owner: "alex", AllowHTTP: true, AllowAdvertisedOriginMismatch: true},
		Coder:    gitlab.Bot{ID: 2, Username: "project_41_bot_2", Name: "alex Batonic Coder", Email: "bot2@example.org"},
		Reviewer: gitlab.Bot{ID: 3, Username: "project_41_bot_3", Name: "alex Batonic Reviewer", Email: "bot3@example.org"}}
}

func TestGitLabForeground(t *testing.T) {
	// Initialize once. Each push still targets an independent repository.
	seed := mainSeed(t)
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	for _, mode := range []string{"sync", "sync-close", "sync-label", "conflict_read_error", "conflict_receipt_error", "moved_target", "target_guard", "blocked_review_refresh", "conflict_during_ci", "edit", "legacy", "fetch", "advance", "revoke", "close-reopen", "label-503", "recovery-close", "nested-close", "nested-label", "nested-assignee", "auto", "grant", "disabled", "submission", "blockers", "approval-error", "approval-stop", "optional", "unknown-note", "missing", "retry_limit", "recover", "startup", "crash", "receipt", "resolved", "unpushed", "repair_startup", "pause", "cancel", "pause/prepare", "cancel/prepare", "pause/withdraw", "cancel/withdraw", "pause/start", "cancel/start", "pause/withdrawn", "cancel/withdrawn"} {
		t.Run(mode, func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			f := &labFixture{t: t, approved: true, recoverReview: mode == "recover" || mode == "approval-error" || mode == "approval-stop", revoke: mode == "revoke" || mode == "close-reopen" || mode == "label-503" || strings.HasPrefix(mode, "nested-"), revocation: mode}
			action, stage, _ := strings.Cut(mode, "/")
			control := action == "pause" || action == "cancel"
			f.approved = stage != "start"
			var reviewerReads atomic.Int32
			verify := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reviewer := r.Header.Get("Private-Token") == "fixture-Reviewer"
				// The first user GET verifies registration, the second starts review preparation.
				barrier := stage == "" && r.Method == "GET" ||
					stage == "prepare" && reviewer && r.URL.Path == "/api/v4/user" && reviewerReads.Add(1) == 2 ||
					stage == "withdraw" && r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/unapprove")
				if control && reviewer && barrier {
					select {
					case verify <- struct{}{}:
					case <-r.Context().Done():
						return
					}
					<-r.Context().Done()
					return
				}
				f.ServeHTTP(w, r)
			}))
			defer server.Close()
			p := offlineLabProject(t, server.URL)
			for _, role := range []string{"Coder", "Reviewer"} {
				if err := p.Token(role).Set("fixture-" + role); err != nil {
					t.Fatal(err)
				}
			}
			// Populate the process-wide mock keyring serially. Once the
			// parent returns, all independent servers only read the map.
			t.Parallel()
			remote := t.TempDir()
			copyGit(t, remote, seed.remote)
			f.mu.Lock()
			f.remote, f.base = remote, seed.base
			f.mu.Unlock()
			db, err := store.Open(ctx, home)
			if err != nil {
				t.Fatal(err)
			}
			p.ID, err = db.RegisterGitLab(ctx, p, "")
			if err != nil {
				t.Fatal(err)
			}
			_ = db.Close()
			cfg, err := config.Load(home, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			cfg.GitLab.Trigger.Labels = []string{"implement"}
			submission := mode == "blockers" || mode == "submission" || mode == "optional" || mode == "unknown-note"
			if mode == "missing" || mode == "startup" || mode == "disabled" || submission {
				cfg.CI.Mode = "disabled"
			}
			if mode == "missing" || mode == "startup" {
				exe, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				args := []string{"-test.run=^TestSilentReviewer$", "--", "silent-review"}
				if mode == "startup" {
					args = []string{"-test.run=^TestSilentReviewer$", "--", filepath.Join(t.TempDir(), "started"), "fail-session"}
				}
				cfg.Agents[cfg.Review.Agent] = config.Agent{Command: exe, Args: args}
			}
			if mode == "grant" {
				cfg.Repair.MaxRounds = 0
			}
			cfg.Execution.MaxTurns = 2
			if mode == "missing" {
				cfg.Execution.MaxTurns = 10
			}
			cfg.Execution.MaxRetries = 1
			cfg.Execution.RetryInterval = time.Millisecond
			if f.recoverReview {
				cfg.Review.Session = "fresh"
			}
			starts := 0
			var resume Resume
			var reviewPath string
			syncRevocation := mode == "sync-label" || mode == "sync-close"
			seedImplementation := syncRevocation || mode == "conflict_read_error" || mode == "moved_target" || mode == "target_guard" || mode == "blocked_review_refresh" || control || f.revoke || mode == "disabled" || submission || mode == "missing" ||
				mode == "startup" || mode == "retry_limit" || mode == "unpushed" || mode == "resolved"
			pass := func(phase string) Result {
				t.Helper()
				db, err := store.Open(ctx, home)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = db.Close() }()
				saved, err := db.FindGitLab(ctx, p.Path)
				if err != nil || saved != p {
					t.Fatal("registration changed")
				}
				d, err := gitLabDispatcher(ctx, db, saved, home, cfg)
				if err != nil {
					t.Fatal(err)
				}
				// Cases without a remote push start with a completed implementation.
				// Keep HTTP pushes and MR creation in the full lifecycle cases.
				if seedImplementation {
					seedImplementation = false
					c := &offlineCoder{t: t, remote: f.remote, source: &offlineSource{baseline: f.base, target: "main"}}
					task := seedReview(ctx, t, d, c)
					if err := db.SaveTitle(ctx, p.ID, task.Issue, "task"); err != nil {
						t.Fatal(err)
					}
					if task.Phase != phase || task.Issue != 42 || task.PullRequest != 7 {
						t.Fatal(task)
					}
					f.mu.Lock()
					f.head = task.HeadSHA
					f.mu.Unlock()
					return result(task)
				}
				d.lab.launch = func(d dispatcher, ctx context.Context, task store.Task, purpose, path string) (coder, error) {
					if mode == "fetch" && phase == "fetch failure" {
						return transientStart(d)(ctx, task)
					}
					starts++
					if mode == "conflict_during_ci" && purpose == "repair" {
						f.mu.Lock()
						f.conflictDuringCI = true
						f.mu.Unlock()
					}
					if mode == "missing" && starts == 3 {
						// A native change request arrives after reservation, during preparation.
						f.mu.Lock()
						f.conflict = true
						f.mu.Unlock()
					}
					if mode == "repair_startup" && purpose == "repair" && starts == 3 {
						return failedOpen{}, nil
					}
					if purpose == "review" && (mode == "missing" || mode == "startup") {
						return d.launchGitLab(ctx, task, purpose, path)
					}
					env, err := d.gitLabEnv(ctx, task, purpose, path)
					if err != nil {
						t.Fatal(err)
					}
					// The outer managed Git executable requires its own fixture dispatch.
					if os.Getenv("BATONIC_TOOLS") != "" {
						env.Env = append(env.Env, "BATONIC_GIT="+os.Getenv("BATONIC_GIT"), "GH_HOST=github.com", "GH_REPO=fixture/test", "BATONIC_AUTH_KEY=fixture")
					}
					values, err := d.workspaceEnv(ctx, task, purpose, path, env.Env, func(dir, ref string) error { return env.Fetch(ctx, dir, task.Target, ref) })
					if err != nil {
						_ = env.Close()
						t.Fatal(err)
					}
					role := agent.Coder
					if purpose == "review" {
						role = agent.Reviewer
						if strings.Contains(strings.Join(values, "\n"), "_GIT_DIR=") {
							t.Fatal("Reviewer received Coder grant")
						}
					} else {
						checkCoderRoots(ctx, t, values[len(values)-2:], path, d.tree(42).Repository)
					}
					all := strings.Join(values, "\n")
					if strings.Contains(all, "fixture-") || !strings.Contains(all, "BATONIC_ROLE="+roleFor(purpose)) {
						t.Fatal("role isolation failed")
					}
					id := string(role)
					if f.recoverReview && role == agent.Reviewer {
						reviewPath = path
						id = fmt.Sprintf("review-%d", task.RunID)
					}
					return &labPeer{env, f, agent.Reference{Role: role, Agent: task.Agent, Workspace: path, ID: id}, task, purpose, mode == "disabled" || submission}, nil
				}
				if phase == "legacy" {
					c := &offlineCoder{t: t, remote: f.remote, source: &offlineSource{baseline: f.base, target: "main"}}
					task, created, err := d.claimTask(ctx, 42)
					if err != nil || !created {
						t.Fatal(err)
					}
					task = publishedRun(ctx, t, d, c, task, publishedTree(ctx, t, d, c))
					task, err = db.Finish(ctx, task, store.Outcome{Reason: "authorization", Branch: "topic", HeadSHA: c.source.pr.HeadSHA})
					if err != nil {
						t.Fatal(err)
					}
					f.mu.Lock()
					f.head = task.HeadSHA
					f.previous, f.base = f.base, strings.Repeat("b", 40)
					f.mu.Unlock()
					resume = Resume{Reauthorize: true, Run: task.RunID, Version: task.Version, SHA: task.HeadSHA, Branch: "topic"}
					return Result{}
				}
				if phase == "lost MR" {
					task, created, err := db.Claim(ctx, p.ID, 42)
					if err != nil || !created {
						t.Fatal(err)
					}
					i, err := d.source.RecheckIssue(ctx, p.Repository, 42, d.labels())
					if err != nil {
						t.Fatal(err)
					}
					if out := d.gitLabTask().implement(ctx, i, &task); out.PullRequest != 7 {
						t.Fatal(out)
					}
					return Result{}
				}
				if phase == "grant" {
					if err := db.SetEnabled(ctx, p.Path, true); err != nil {
						t.Fatal(err)
					}
					task, e := db.Task(ctx, p.ID, 42)
					if e != nil {
						t.Fatal(e)
					}
					if err := d.grantRepair(ctx, task); err != nil {
						t.Fatal(err)
					}
					return Result{}
				}
				var issue int64
				if resume.Run != 0 {
					issue = 42
				}
				res, err := d.run(ctx, issue, resume)
				if phase == "fetch failure" {
					if err != nil || len(res) != 1 || res[0].Reason != store.StartupFetch {
						t.Fatal(res, err)
					}
					return res[0]
				}
				if phase == "rejected" {
					if err == nil || len(res) != 0 {
						t.Fatal("accepted invalid recovery", res)
					}
					return Result{}
				}
				if err != nil || len(res) != 1 || res[0].Issue != 42 || res[0].PullRequest != 7 || res[0].Phase != phase {
					t.Fatalf("expected %s, got %+v %v", phase, res, err)
				}
				return res[0]
			}
			if mode == "legacy" {
				pass("legacy")
				pass("Reviewing")
				pass("rejected")
				resume = Resume{}
				if got := pass("Reviewing"); got.Verdict != "CHANGES_REQUESTED" || starts != 1 {
					t.Fatal(got, starts)
				}
				return
			}
			if mode == "fetch" {
				pass("fetch failure")
				resume = failedStartup(t, home, store.StartupFetch)
				f.mu.Lock()
				f.previous, f.base = f.base, advanceRemote(t, remote, f.base)
				f.mu.Unlock()
				pass("Reviewing")
				pass("rejected")
				task, err := openOfflineStore(t, home).Task(ctx, p.ID, 42)
				if err != nil || task.BaselineSHA != f.base || task.Turns != 1 || starts != 1 {
					t.Fatal(task, err)
				}
				return
			}
			if mode == "crash" || mode == "receipt" || mode == "recovery-close" {
				pass("lost MR")
				pass("Reviewing")
				db, err := store.Open(ctx, home)
				if err != nil {
					t.Fatal(err)
				}
				d, err := gitLabDispatcher(ctx, db, p, home, cfg)
				if err != nil {
					t.Fatal(err)
				}
				task := recoveryTask(t, d)
				follow, why := d.plan(ctx, task, workflow.Review, false)
				if why != "" || !follow.prepare(ctx, task) {
					t.Fatal(why)
				}
				active, err := db.BeginRun(ctx, task, "review", follow.name, follow.path)
				if err != nil {
					t.Fatal(err)
				}
				active, err = db.SaveSession(ctx, active, "review-session", nil)
				if err != nil {
					t.Fatal(err)
				}
				active, err = db.StartTurn(ctx, active)
				if err != nil {
					t.Fatal(err)
				}
				if mode != "crash" {
					if err = db.RecordApproval(ctx, active, 73, p.Reviewer.ID); err != nil {
						t.Fatal(err)
					}
				}
				if err = db.ConfirmExit(ctx, active); err != nil {
					t.Fatal(err)
				}
				if err = db.Close(); err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "recovery-close":
					for _, revoked := range []bool{true, false, false} {
						f.mu.Lock()
						f.revoked = revoked
						f.mu.Unlock()
						got := pass("Blocked")
						if got.Reason != "authorization" || revoked && (got.Verdict != "" || got.IssueState != "closed") {
							t.Fatal(got)
						}
					}
				case "receipt":
					if got := pass("Reviewing"); got.Verdict != "APPROVED" {
						t.Fatal(got)
					}
				default:
					for range 2 {
						if got := pass("Blocked"); got.Verdict == "APPROVED" {
							t.Fatal(got)
						}
					}
				}
				if starts != 1 || f.withdrawals != 0 || f.approvals != 0 {
					t.Fatal("replayed remote write")
				}
				return
			}
			pass("Reviewing")
			checkConflictRead := func() {
				t.Helper()
				originalStarts := starts
				f.mu.Lock()
				f.mergeConflict, f.failApproval = true, true
				f.mu.Unlock()
				got := pass("Blocked")
				rows, err := store.ReadStatus(ctx, home, false, 42)
				if err != nil || len(rows) != 1 || got.Reason != "merge_conflict" || got.Rounds != 0 || !rows[0].ReviewUnknown || rows[0].Mergeability != "conflict" || f.failApproval {
					t.Fatal(got, rows, err)
				}
				f.mu.Lock()
				f.mergeConflict = false
				f.mu.Unlock()
				if next := pass("Blocked"); next.Reason != "merge_conflict" || next.Rounds != 0 || starts != originalStarts {
					t.Fatal(next, starts)
				}
			}
			if mode == "conflict_read_error" {
				checkConflictRead()
				return
			}
			if mode == "target_guard" {
				f.mu.Lock()
				f.base = strings.Repeat("c", 40)
				f.checking = true
				f.mu.Unlock()
				if got := pass("Blocked"); got.Reason != "base_changed" || got.Rounds != 0 || starts != 0 {
					t.Fatal(got, starts)
				}
				return
			}
			if mode == "moved_target" {
				f.mu.Lock()
				f.mergeConflict = true
				f.approved = false
				f.conflict = true
				f.mu.Unlock()
				if got := pass("Blocked"); got.Reason != "merge_conflict" {
					t.Fatal(got)
				}
				f.mu.Lock()
				f.base = strings.Repeat("c", 40)
				f.checking = true
				f.mergeConflict = false
				f.failApproval = true
				f.mu.Unlock()
				pass("Blocked")
				rows, err := store.ReadStatus(ctx, home, false, 42)
				if err != nil || len(rows) != 1 || rows[0].Mergeability != "" || !rows[0].MergeUnknown || rows[0].Review != "" || starts != 0 {
					t.Fatal(rows, err)
				}
				return
			}
			if mode == "blocked_review_refresh" {
				for i, want := range []string{"changes requested", "pending", "changes requested"} {
					f.mu.Lock()
					f.approved = false
					f.mergeConflict = i == 0
					f.conflict = i != 1
					f.mu.Unlock()
					if got := pass("Blocked"); got.Reason != "merge_conflict" || got.Rounds != 0 || starts != 0 {
						t.Fatal(got, starts)
					}
					rows, err := store.ReadStatus(ctx, home, false, 42)
					if err != nil || len(rows) != 1 || rows[0].Review != want || rows[0].ReviewUnknown || (rows[0].Mergeability == "conflict") != (i == 0) {
						t.Fatal(rows, err)
					}
				}
				return
			}
			if syncRevocation {
				db := openOfflineStore(t, home)
				original, err := db.Task(ctx, p.ID, 42)
				if err != nil {
					t.Fatal(err)
				}
				f.mu.Lock()
				f.approved, f.conflict, f.mergeConflict = false, true, true
				f.previous, f.base = f.base, advanceRemote(t, remote, f.base)
				// The first revision reads the issue twice, then authority
				// reads it once. Revoke only on the next revision read.
				f.revoked = true
				f.mu.Unlock()
				for range 2 {
					got := pass("Blocked")
					f.mu.Lock()
					f.revoked = false
					reads := f.revokedReads
					f.mu.Unlock()
					if got.Reason != "authorization" || got.Rounds != 0 || starts != 0 || reads < 4 {
						t.Fatal(got, starts, reads)
					}
					saved, err := db.Task(ctx, p.ID, 42)
					if err != nil || saved.RunID != original.RunID || saved.Reason != "authorization" || mode == "sync-close" && saved.IssueState != "closed" {
						t.Fatal(saved, err)
					}
				}
				return
			}
			if mode == "sync" {
				f.mu.Lock()
				old := f.head
				f.approved, f.conflict = false, true
				f.previous, f.base = f.base, advanceRemote(t, remote, f.base)
				f.mu.Unlock()
				pass("Reviewing")
				task, err := openOfflineStore(t, home).Task(ctx, p.ID, 42)
				if err != nil || task.HeadSHA == old || task.HeadSHA != f.head || task.RepairRounds != 1 || starts != 2 || acceptanceGit(t, remote, "rev-parse", "main") != f.base {
					t.Fatal(task, err)
				}
				return
			}
			if control {
				db, err := store.Open(ctx, home)
				if err != nil {
					t.Fatal(err)
				}
				d, err := gitLabDispatcher(ctx, db, p, home, cfg)
				if err != nil {
					t.Fatal(err)
				}
				if stage == "start" || stage == "withdrawn" {
					d.lab.launch = func(d dispatcher, ctx context.Context, task store.Task, purpose, path string) (coder, error) {
						env, err := d.gitLabEnv(ctx, task, purpose, path)
						if err != nil {
							return nil, err
						}
						verify <- struct{}{}
						<-ctx.Done()
						return d.startAgent(ctx, task, purpose, path, env, env.Env, nil)
					}
				}
				s := newScheduler(1)
				done := make(chan error, 1)
				runCtx, stop := context.WithCancel(ctx)
				defer stop()
				go func() { _, err := s.pass(runCtx, d, 42, Resume{}); done <- err }()
				receive(t, verify)
				if err := s.control(ctx, db, controlKey(t, d, 42, action), nil); err != nil {
					t.Fatal(err)
				}
				if err := receive(t, done); err != nil {
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				reopened := reopenPoll(t, d)
				saved := recoveryTask(t, reopened)
				proof, err := reopened.db.Recovery(ctx, saved)
				mutation := stage == "withdraw" || stage == "withdrawn"
				if err != nil || proof.Exited || (saved.Reason == terminationUnconfirmed) != mutation || saved.Turns != 0 || saved.Cancelled != (action == "cancel") || saved.Paused != (action == "pause") || (proof.Purpose == "unstarted_review") != (action == "pause" && !mutation) {
					t.Fatal(saved, proof, err)
				}
				f.mu.Lock()
				defer f.mu.Unlock()
				wantWithdrawals := 0
				if stage == "withdrawn" {
					wantWithdrawals = 1
				}
				if f.approvals != 0 || f.withdrawals != wantWithdrawals {
					t.Fatal("changed remote approval")
				}
				return
			}
			if f.revoke {
				for range 2 {
					if r := pass("Blocked"); r.Reason != "authorization" || f.approvals != 0 || starts != 1 || strings.HasPrefix(mode, "nested-") && f.revokedReads != 2 {
						t.Fatal(r, starts, f.approvals)
					}
				}
				return
			}
			if mode == "blockers" {
				if r := pass("Reviewing"); r.Verdict != "CHANGES_REQUESTED" || f.discussions != 2 || f.approvals != 0 || starts != 1 || r.Rounds != 0 {
					t.Fatal(r, starts, f.discussions, f.approvals)
				}
				return
			}
			if mode == "unknown-note" {
				if r := pass("Blocked"); r.Reason != "review_submission_uncertain" || f.discussions != 1 || f.approvals != 0 || starts != 1 {
					t.Fatal(r, starts, f.discussions, f.approvals)
				}
				pass("Blocked")
				return
			}
			if submission {
				if r := pass("Reviewing"); r.Verdict != "APPROVED" || r.Rounds != 0 || f.approvals != 1 || starts != 1 {
					t.Fatal(r, starts, f.approvals)
				}
				if mode == "optional" && f.discussions != 1 {
					t.Fatal(f.discussions)
				}
				pass("AwaitingMerge")
				return
			}
			if mode == "disabled" {
				if r := pass("Reviewing"); r.Verdict != "APPROVED" || r.CI != "disabled" {
					t.Fatal(r)
				}
				pass("AwaitingMerge")
				if f.ciReads != 0 || f.approvals != 1 {
					t.Fatal("unexpected disabled CI behavior")
				}
				f.mu.Lock()
				f.approved = false
				f.mu.Unlock()
				if r := pass("Blocked"); r.Reason != "review_missing" {
					t.Fatal(r)
				}
				return
			}
			if mode == "startup" {
				if r := pass("Blocked"); r.Reason != store.StartupSession {
					t.Fatal(r)
				}
				resume = failedStartup(t, home, store.StartupSession)
				f.mu.Lock()
				f.approved = true
				f.mu.Unlock()
				pass("rejected")
				f.mu.Lock()
				f.approved = false
				f.mu.Unlock()
				if r := pass("Blocked"); r.Reason != "review_missing" || starts != 2 || f.withdrawals != 1 || f.approvals != 0 {
					t.Fatal(r, starts, f.withdrawals)
				}
				pass("rejected")
				return
			}
			if mode == "missing" {
				if r := pass("Blocked"); r.Reason != "review_missing" || r.CI != "disabled" || f.ciReads != 0 || f.approvals != 0 {
					t.Fatal(r)
				}
				missingRun := func(turns int) Resume {
					t.Helper()
					db, err := store.Open(ctx, home)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = db.Close() }()
					task, err := db.Task(ctx, p.ID, 42)
					if err != nil || task.Turns != turns || task.Reason != "review_missing" {
						t.Fatal(task, err)
					}
					return Resume{Run: task.RunID, SHA: task.HeadSHA}
				}
				resume = missingRun(2)
				pass("rejected")
				f.mu.Lock()
				f.ownerNote = true
				base := f.base
				f.base = strings.Repeat("a", 40)
				f.mu.Unlock()
				pass("rejected")
				f.mu.Lock()
				f.base = base
				f.approved = true
				f.mu.Unlock()
				pass("rejected")
				f.mu.Lock()
				f.approved = false
				f.mu.Unlock()
				if out := pass("Blocked"); out.Reason != "review_missing" || starts != 2 || f.withdrawals != 1 || f.approvals != 0 {
					t.Fatal(out, starts)
				}
				pass("rejected")
				resume = missingRun(1)
				pass("rejected")
				f.mu.Lock()
				f.ownerNote = false
				f.mu.Unlock()
				pass("rejected")
				f.mu.Lock()
				f.ownerNote = true
				f.noteBody = "Updated result"
				f.mu.Unlock()
				pass("Reviewing")
				current, err := openOfflineStore(t, home).Task(ctx, p.ID, 42)
				if err != nil || current.Turns != 0 || current.RepairRounds != 0 || starts != 3 || f.approvals != 0 || f.withdrawals != 1 {
					t.Fatal(current, err, starts)
				}
				pass("rejected")
				return
			}
			if r := pass("Reviewing"); r.Verdict != "CHANGES_REQUESTED" || r.CI != "failed" {
				t.Fatal(r)
			}
			view, err := store.ReadDashboard(ctx, home, 42)
			if err != nil || len(view.Tasks) != 1 || view.Tasks[0].Title != "task" || view.Tasks[0].Review != "changes requested" || view.Tasks[0].CIState != "failed" {
				t.Fatal(view, err)
			}
			if mode == "conflict_receipt_error" {
				checkConflictRead()
				return
			}
			if mode == "conflict_during_ci" {
				got := pass("Blocked")
				saved, err := openOfflineStore(t, home).Task(ctx, p.ID, 42)
				if err != nil || !f.mergeConflict || got.Rounds != 0 || saved.Turns != 0 || saved.RepairRounds != 0 || f.reply || starts != 3 {
					t.Fatal(got, saved, err, starts)
				}
				return
			}
			if mode == "grant" {
				if r := pass("Blocked"); r.Reason != "repair_limit" {
					t.Fatal(r)
				}
				pass("grant")
				if r := pass("Reviewing"); r.Rounds != 1 || !f.reply {
					t.Fatal(r)
				}
				return
			}
			if mode == "repair_startup" {
				if r := pass("Blocked"); r.Reason != store.StartupResumeSession || r.Rounds != 0 {
					t.Fatal(r)
				}
				resume = failedStartup(t, home, store.StartupResumeSession)
				resume.Coding, resume.Repair = false, true
				f.mu.Lock()
				f.approved = true
				f.mu.Unlock()
				pass("rejected")
				f.mu.Lock()
				f.approved = false
				f.mu.Unlock()
				if r := pass("Reviewing"); r.Rounds != 1 || !f.reply || starts != 4 || f.withdrawals != 1 {
					t.Fatal(r, starts)
				}
				pass("rejected")
				return
			}
			if mode == "resolved" {
				db := openOfflineStore(t, home)
				d, err := gitLabDispatcher(ctx, db, p, home, cfg)
				if err != nil {
					t.Fatal(err)
				}
				task := recoveryTask(t, d)
				task.Phase, task.RepairRounds = "Repairing", 1
				f.mu.Lock()
				f.mergeConflict = true
				f.mu.Unlock()
				plan := followup{purpose: "repair", path: task.Workspace, tree: d.tree(42), resumeTarget: task.BaselineSHA}
				if _, why := d.beforeTurn(ctx, task, &plan); why != "merge_conflict" {
					t.Fatal(why)
				}
				admin := fixtureGit(ctx, t, task.Workspace, "rev-parse", "--absolute-git-dir")
				if err := os.WriteFile(filepath.Join(admin, "MERGE_HEAD"), []byte(task.BaselineSHA+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, why := d.beforeTurn(ctx, task, &plan); why != "" {
					t.Fatal(why)
				}
				f.mu.Lock()
				f.approved = true
				f.mu.Unlock()
				if _, why := d.beforeTurn(ctx, task, &plan); why == "" {
					t.Fatal("accepted conflicting review signals")
				}
				return
			}
			if mode == "unpushed" {
				db, err := store.Open(ctx, home)
				if err != nil {
					t.Fatal(err)
				}
				d := dispatcher{db: db, p: project{ID: p.ID}, cfg: cfg}
				active, local := unpushedRepair(t, d)
				if err = db.Close(); err != nil {
					t.Fatal(err)
				}
				f.mu.Lock()
				f.merged = true
				f.mu.Unlock()
				pass("Done")
				d = reopenPoll(t, dispatcher{home: home, p: d.p})
				checkRetainedRepair(t, d, active, local)
				if starts != 1 {
					t.Fatal("extra launch")
				}
				return
			}
			f.mu.Lock()
			f.failReads = 1
			if mode == "retry_limit" {
				f.failReads = 3
			}
			f.mu.Unlock()
			if mode == "retry_limit" {
				if r := pass("Blocked"); r.Reason != "ci_infrastructure" || r.Rounds != 0 || f.failReads != 1 || starts != 1 {
					t.Fatal(r)
				}
				return
			}
			if r := pass("Reviewing"); r.Rounds != 1 || !f.reply {
				t.Fatal(r)
			}
			if f.recoverReview {
				if r := pass("Blocked"); r.Reason != "uncertain" {
					t.Fatal(r)
				}
				pass("Blocked")
				status, err := store.ReadStatus(ctx, home, false, 42)
				if err != nil || len(status) != 1 || status[0].Status != "blocked" || status[0].Reason != "uncertain" {
					t.Fatal(status, err)
				}
				run := status[0].RunID
				resume = Resume{Run: run - 1, SHA: f.head}
				pass("rejected")
				resume = Resume{Run: run, SHA: seed.base}
				pass("rejected")
				resume.SHA = f.head
				cfg.Review.Session = "resume"
				pass("rejected")
				cfg.Review.Session = "fresh"
				dirty := filepath.Join(reviewPath, "untracked")
				if err := os.WriteFile(dirty, []byte("local edits"), 0600); err != nil {
					t.Fatal(err)
				}
				pass("rejected")
				if err := os.Remove(dirty); err != nil {
					t.Fatal(err)
				}
				cfg.GitLab.Trigger.Labels = []string{"other"}
				pass("rejected")
				cfg.GitLab.Trigger.Labels = []string{"implement"}
				f.mu.Lock()
				f.conflict = true
				f.mu.Unlock()
				pass("rejected")
				f.mu.Lock()
				f.conflict = false
				f.approved = false
				f.mu.Unlock()
				pass("rejected")
				unchanged, err := store.ReadStatus(ctx, home, false, 42)
				if err != nil || len(unchanged) != 1 || unchanged[0].RunID != run || unchanged[0].Reason != "uncertain" {
					t.Fatal(unchanged, err)
				}
				f.mu.Lock()
				f.approved = true
				f.mu.Unlock()
				if starts != 4 || f.withdrawals != 1 || f.approvals != 1 {
					t.Fatal("premature write or launch")
				}
				if r := pass("Reviewing"); r.Rounds != 1 {
					t.Fatal(r)
				}
				pass("rejected")
				resume = Resume{}
				for range 2 {
					if r := pass("AwaitingMerge"); r.Verdict != "APPROVED" {
						t.Fatal(r)
					}
				}
				after, err := store.ReadStatus(ctx, home, false, 42)
				if err != nil || len(after) != 1 || after[0].RunID <= run || after[0].ReviewerSession == status[0].ReviewerSession || after[0].Status != "verified" || starts != 5 || f.withdrawals != 2 || f.approvals != 2 {
					t.Fatal(after, err, starts, f.withdrawals, f.approvals)
				}
				return
			}
			if r := pass("Reviewing"); r.Verdict != "APPROVED" || r.CI != "passed" {
				t.Fatal(r)
			}
			pass("AwaitingMerge")
			pass("AwaitingMerge")
			f.mu.Lock()
			f.merged = true
			f.mu.Unlock()
			if r := pass("Done"); r.IssueState != "open" || r.Cleanup != "coding and review trees removed" || starts != 4 || f.approvals != 1 || f.withdrawals != 1 {
				t.Fatal(r, starts, f.approvals, f.withdrawals)
			}
		})
	}
}

func roleFor(purpose string) string {
	if purpose == "review" {
		return "Reviewer"
	}
	return "Coder"
}

func osOrigin(env []string) string {
	for _, item := range env {
		if origin, ok := strings.CutPrefix(item, "GITLAB_URI="); ok {
			return origin
		}
	}
	return ""
}

// TestSilentReviewer exercises the shared ACP launch path. Neither a message
// claiming approval nor repeated end_turn results can approve the MR.
func TestSilentReviewer(t *testing.T) {
	mode := os.Args[len(os.Args)-1]
	if mode != "silent-review" && mode != "fail-session" {
		return
	}
	if os.Getenv("BATONIC_ROLE") != "Reviewer" || os.Getenv("BATONIC_MANAGED_GIT_DIR") != "" || os.Getenv("BATONIC_CODER_GIT_DIR") != "" || os.Getenv("GITLAB_TOKEN") == "" || os.Getenv("GITLAB_TOKEN") == "fixture-Reviewer" {
		os.Exit(1)
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var msg struct {
			ID     int
			Method string
		}
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			os.Exit(1)
		}
		var result string
		switch msg.Method {
		case "initialize":
			result = `{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}`
		case "session/new":
			if mode == "fail-session" {
				marker := os.Args[len(os.Args)-2]
				if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
					if os.WriteFile(marker, []byte("started"), 0600) != nil {
						os.Exit(2)
					}
					os.Exit(1)
				}
			}
			result = `{"sessionId":"review-only"}`
		case "session/load":
			result = `{}`
		case "session/prompt":
			fmt.Println(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"review-only","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"APPROVED"}}}}`)
			result = `{"stopReason":"end_turn"}`
		default:
			os.Exit(1)
		}
		fmt.Printf("{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":%s}\n", msg.ID, result)
	}
	os.Exit(0)
}
