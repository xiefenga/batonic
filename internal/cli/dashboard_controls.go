package cli

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
)

type taskAction struct {
	target                      ipc.MergeTarget
	preview                     ipc.MergeResult
	link                        string
	key                         rune
	label, effect, url          string
	control                     ipc.Control
	project, role, head, reason string
}

var githubLinkPath = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

func taskLink(t store.TaskStatus) (string, string) {
	if t.Issue <= 0 {
		return "", ""
	}
	base := "https://github.com/" + t.Repository
	kind, label, number := "issues", "Issue", t.Issue
	if t.GitLab {
		p := gitlab.Project{Host: t.Host, AllowHTTP: strings.HasPrefix(t.Host, "http://")}
		if t.Repository == "" || p.RepositoryPath(t.Host+"/"+t.Repository+".git") != t.Repository {
			return "", ""
		}
		base = t.Host + "/" + t.Repository + "/-"
	} else if t.Host != "github.com" || !githubLinkPath.MatchString(t.Repository) || strings.HasSuffix(t.Repository, "/.") || strings.HasSuffix(t.Repository, "/..") {
		return "", ""
	}
	if t.PullRequest > 0 {
		kind, label, number = "pull", "PR", t.PullRequest
		if t.GitLab {
			kind, label = "merge_requests", "MR"
		}
	}
	return fmt.Sprintf("%s/%s/%d", base, kind, number), "Open " + label
}

func openLink(ctx context.Context, link string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		return exec.CommandContext(ctx, "open", link).Run()
	case "windows":
		return exec.CommandContext(ctx, "rundll32.exe", "url.dll,FileProtocolHandler", link).Run()
	default:
		return exec.CommandContext(ctx, "xdg-open", link).Run()
	}
}

func (d *dashboard) actions() []taskAction {
	if d.tab != 0 || d.editing || d.busy || len(d.rows) == 0 {
		return nil
	}
	v := d.views[0]
	if v.index >= len(d.rows) || d.rows[v.index].id != v.id {
		return nil
	}
	t := *d.rows[v.index].task
	var actions []taskAction
	if link, label := taskLink(t); link != "" {
		actions = append(actions, taskAction{key: 'o', label: label, url: link})
	}
	if d.frozen || d.resuming {
		return actions
	}
	return append(actions, d.controlsFor(t)...)
}

func (u update) controlsFor(t store.TaskStatus) []taskAction {
	if u.failed || !u.online || !u.controls || u.at.IsZero() {
		return nil
	}
	return taskControls(t, u.data.Projects, u.mergeEnabled[t.ProjectID])
}

func taskControls(t store.TaskStatus, projects []store.ProjectStatus, mergeEnabled bool) []taskAction {
	var actions []taskAction
	if t.Cancelled || t.Phase == "Done" || t.ProjectID <= 0 || t.Issue <= 0 || t.ID <= 0 || t.Version <= 0 {
		return actions
	}
	for _, p := range projects {
		if p.ID != t.ProjectID || p.Host != t.Host || p.Repository != t.Repository {
			continue
		}
		a := taskAction{project: project(t.Host, t.Repository), role: statusValue(t.Role), head: statusValue(t.HeadSHA), reason: statusValue(t.Reason),
			control: ipc.Control{Project: t.ProjectID, Issue: t.Issue, Task: t.ID, Version: t.Version}}
		if a.head == "-" {
			a.head = statusValue(t.Revision)
		}
		if a.reason == "-" {
			a.reason = statusValue(t.Phase)
		}
		if t.PullRequest > 0 && t.HeadSHA != "" && t.Target != "" {
			if link, _ := taskLink(t); link != "" {
				m := a
				m.key, m.label, m.link, m.target = 'a', "Auto-merge", link, mergeTarget(t)
				m.target.Consent = "toggle"
				actions = append(actions, m)
			}
		}
		if mergeEnabled && (t.MergeState == "" || t.MergeState == "rejected" || t.MergeState == "withdrawn") && p.Enabled && !t.Paused && t.Phase == "AwaitingMerge" && t.PullRequest > 0 && t.Target != "" && t.HeadSHA != "" {
			if link, _ := taskLink(t); link != "" {
				m := a
				m.key, m.label, m.link, m.target = 'm', "Merge", link, mergeTarget(t)
				actions = append(actions, m)
			}
		}
		if p.Enabled && t.CanGrant && t.Phase == "Blocked" && t.Reason == "repair_limit" && !t.Paused && t.PullRequest > 0 && !t.GrantPending {
			label := "PR"
			if t.GitLab {
				label = "MR"
			}
			a.key, a.label, a.control.Action = 'g', "Grant repair", "grant-repair"
			a.effect = fmt.Sprintf("%s %s · %d repairs used. Allow round %d only.", label, change(t), t.RepairRounds, t.RepairRounds+1)
			actions = append(actions, a)
		}
		if !t.Paused {
			a.key, a.label, a.control.Action, a.effect = 'p', "Pause", "pause", "Stop dispatch and request shutdown. Preserve work."
			actions = append(actions, a)
		} else if p.Enabled && resumeAvailable(t) && t.Status != "running" {
			a.key, a.label, a.control.Action, a.effect = 'p', "Resume", "resume", "Clear pause after checks. Existing blocks remain."
			actions = append(actions, a)
		}
		a.key, a.label, a.control.Action, a.effect = 'x', "Cancel", "cancel", "Permanently cancel this task. Preserve work."
		return append(actions, a)
	}
	return actions
}

func (d *dashboard) actionKeys() []string {
	var keys []string
	for _, a := range d.actions() {
		keys = append(keys, string(a.key)+" "+a.label)
	}
	return keys
}

func (a taskAction) snapshot() taskAction {
	a.preview = ipc.MergeResult{}
	return a
}

func (a taskAction) prompt() string {
	if a.key == 'm' || a.key == 'a' {
		return mergePrompt(a.target, a.link, a.preview)
	}
	c := a.control
	return fmt.Sprintf("%s P%d %s #%d\nTask %d v%d  Role %s\nHead %s\nReason %s\n%s", a.label, c.Project, a.project, c.Issue, c.Task, c.Version, a.role, a.head, a.reason, a.effect)
}

func (d *dashboard) confirmKey(k rune) {
	switch k {
	case 27, 'n':
		d.confirm = nil
		d.offset = 0
	case 'j', down:
		d.offset++
	case 'k', up:
		d.offset = max(0, d.offset-1)
	case 'y':
		if d.confirmReady {
			d.request = d.confirm
			d.confirm = nil
			d.offset = 0
		}
	}
}

// The daemon performs the final version check atomically with the write.
func (a taskAction) submit(ctx context.Context, home string, load func(context.Context) update, apply func(context.Context, string, ipc.Control) error) string {
	if a.url != "" {
		if openLink(ctx, a.url) != nil {
			return "Open failed"
		}
		return "Open request completed"
	}
	u := load(ctx)
	if time.Since(u.at) <= 3*time.Second {
		for _, t := range u.data.Tasks {
			if t.ID == a.control.Task && slices.Contains(u.controlsFor(t), a.snapshot()) {
				if a.key == 'm' || a.key == 'a' {
					if a.preview.Ticket == "" {
						return "Preview again before confirming."
					}
					r, err := controlEndpoint.Merge(ctx, home, a.target, a.preview.Ticket)
					return mergeOutcome(r, err, true)
				}
				err := apply(ctx, home, a.control)
				switch {
				case err == nil:
					return controlNotice(ctx, home, a.control, "Completed: control recorded. Check shutdown in status.")
				case errors.Is(err, ipc.ErrRefused):
					return "Refused: check version and permissions."
				default:
					return "Unknown outcome: verify status before retrying."
				}
			}
		}
	}
	return "Stale selection: no control sent."
}

// A pending preview can be abandoned while the daemon checks live evidence.
func (d *dashboard) finishPreview(r ipc.MergeResult) {
	d.busy = false
	a := d.preview
	d.preview = nil
	if a == nil {
		return
	}
	if !slices.Contains(d.actions(), *a) || time.Since(d.at) > 3*time.Second {
		d.notice = "Stale selection: preview cancelled."
		return
	}
	if r.State != "ready" || r.Ticket == "" {
		d.notice = mergeOutcome(r, nil, false)
		return
	}
	a.preview = r
	d.confirm = a
	d.offset = 0
	d.confirmReady = false
	d.notice = ""
}
