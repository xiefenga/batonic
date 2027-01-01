package cli

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func mergeTarget(t store.TaskStatus) ipc.MergeTarget {
	return ipc.MergeTarget{Project: t.ProjectID, Issue: t.Issue, Task: t.ID, Version: t.Version, Change: t.PullRequest, Host: t.Host, Repository: t.Repository, Head: t.HeadSHA, Target: t.Target, GitLab: t.GitLab}
}

func mergePrompt(m ipc.MergeTarget, link string, r ipc.MergeResult) string {
	if m.Consent != "" {
		effect := "Enable automatic merging for this task and future revisions of this change. Each new head must pass checks and review."
		if r.Decision == "off" {
			effect = "Disable automatic merging for this task, including future revisions. Overrides inherited auto."
		}
		return fmt.Sprintf("Task scope P%d %s #%d (task %d v%d)\n%s\nHead %s\nTarget %s\nMethod %s\nInherited mode %s\n%s\n%s", m.Project, statusValue(project(m.Host, m.Repository)), m.Issue, m.Task, m.Version, statusValue(link), statusValue(m.Head), statusValue(m.Target), r.Method, r.Policy, statusValue(r.Checks), effect)
	}
	op := "Merge"
	if r.Queue {
		op = "Enqueue"
	}
	return fmt.Sprintf("Ready for confirmation\nProject P%d %s\nIssue #%d  Task %d v%d\nChange %s\nSource SHA %s\nTarget %s\nMethod %s\nChecks %s\n%s this revision once?", m.Project, statusValue(project(m.Host, m.Repository)), m.Issue, m.Task, m.Version, statusValue(link), statusValue(m.Head), statusValue(m.Target), r.Method, statusValue(r.Checks), op)
}

func mergeOutcome(r ipc.MergeResult, err error, submitted bool) string {
	if err != nil && !submitted {
		return "Preview unavailable. Check the running daemon and Batonic home."
	}
	switch r.State {
	case "enabled":
		return "Automatic merging enabled for this task, including future revisions. Each head requires fresh verification."
	case "already-merged":
		return "Automatic merging disabled. The change already merged."
	case "removed":
		return "Automatic merging disabled. The platform queue entry is no longer active."
	case "removal-unconfirmed":
		return "Automatic merging disabled locally. Removal is unconfirmed. Check the platform immediately."
	case "disabled":
		return "Automatic merging disabled for this task. Check the platform for any outstanding submission."
	case "waiting":
		return "Waiting in Batonic. The daemon will recheck this request before submission."
	case "pending":
		return "Merging. Waiting for platform confirmation."
	case "queued":
		return "Queued on the platform. Check status for completion."
	case "merged":
		return "Merged. Confirmed by the platform."
	case "rejected":
		return "Refused by the platform. Refresh status before retrying."
	case "refused":
		return "Refused: " + statusValue(r.Reason)
	default:
		return "Merge outcome uncertain. Check status and the platform before retrying."
	}
}

func confirmEnabled(home string, id int64) bool {
	cfg, err := config.Load(home, id)
	return err == nil && cfg.Merge.Mode == "confirm"
}

func uniqueChange(tasks []store.TaskStatus) (ipc.MergeTarget, string, error) {
	if len(tasks) != 1 {
		return ipc.MergeTarget{}, "", registrationFailure("Expected one matching task. Check 'batonic status --issue N' and select the project in the dashboard.")
	}
	t := tasks[0]
	link, _ := taskLink(t)
	if t.PullRequest <= 0 || link == "" {
		return ipc.MergeTarget{}, "", registrationFailure("No verified PR or MR link. Check task status.")
	}
	m := mergeTarget(t)
	m.Unique = true
	return m, link, nil
}

func mergeCommand() *cobra.Command { return changeCommand(false) }
func changeCommand(auto bool) *cobra.Command {
	var off bool
	cmd := &cobra.Command{Use: "merge ISSUE", Short: "Preview and confirm one PR or MR through the daemon", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		issue, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || issue <= 0 || strconv.FormatInt(issue, 10) != args[0] {
			return registrationFailure("Specify a positive issue number.")
		}
		home, err := config.Home()
		if err != nil {
			return registrationFailure("Check BATONIC_HOME.")
		}
		ctx := cmd.Context()
		read := func() (ipc.MergeTarget, string, error) {
			tasks, err := store.ReadStatus(ctx, home, true, issue)
			if err != nil {
				return ipc.MergeTarget{}, "", registrationFailure("Cannot read status. Check BATONIC_HOME and database access.")
			}
			m, link, err := uniqueChange(tasks)
			if auto {
				m.Consent = "on"
				if off {
					m.Consent = "off"
				}
			}
			return m, link, err
		}
		m, link, err := read()
		if err != nil {
			return err
		}
		if !auto && !confirmEnabled(home, m.Project) {
			return registrationFailure("Confirmation disabled. Merge manually at " + statusValue(link) + " or check trusted merge.mode settings.")
		}
		term, ok := statusTerminal(cmd.InOrStdin(), cmd.OutOrStdout(), false)
		if !ok && auto {
			return registrationFailure("Use an interactive terminal to change automatic merge consent.")
		}
		if !ok {
			return registrationFailure("Confirmation requires interactive input and output. Use a terminal or merge manually at " + statusValue(link))
		}
		r, err := controlEndpoint.Merge(ctx, home, m, "")
		if err != nil || r.State != "ready" {
			return printMergeResult(cmd, r, err, false)
		}
		yes, err := askMerge(ctx, term, mergePrompt(m, link, r))
		if err != nil {
			return err
		}
		if !yes {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Cancelled. No merge sent.")
			return err
		}
		current, _, err := read()
		if err != nil || current != m || !auto && !confirmEnabled(home, m.Project) {
			return registrationFailure("Selection or settings changed. Preview again.")
		}
		r, err = controlEndpoint.Merge(ctx, home, m, r.Ticket)
		return printMergeResult(cmd, r, err, true)
	}}
	if auto {
		cmd.Use = "auto-merge ISSUE"
		cmd.Short = "Enable automatic merging for one task or withdraw consent with --off"
		cmd.Flags().BoolVar(&off, "off", false, "Disable automatic merging even when inherited")
		return cmd
	}
	cmd.SetHelpTemplate("Usage:\n  batonic task merge ISSUE\n\nRequires trusted merge.mode confirm, a running daemon and an interactive terminal. Review the exact change, then press y to confirm once or Esc to cancel. Use batonic status --once --issue N for read-only details.\n")
	return cmd
}

func printMergeResult(cmd *cobra.Command, r ipc.MergeResult, err error, submitted bool) error {
	text := mergeOutcome(r, err, submitted)
	if err != nil || r.State != "waiting" && r.State != "queued" && r.State != "pending" && r.State != "merged" && r.State != "enabled" && r.State != "disabled" && r.State != "already-merged" && r.State != "removed" {
		return registrationFailure(text)
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), text)
	return err
}

type mergeScreen interface {
	screen
	pendingInput() (bool, error)
}

func askMerge(ctx context.Context, t mergeScreen, prompt string) (yes bool, err error) {
	restore, err := t.enter()
	if err != nil {
		return false, err
	}
	defer func() {
		if e := restore(); e != nil {
			yes, err = false, e
		}
	}()
	if err = t.write(prompt + " [y confirm / Esc cancel]\n"); err != nil {
		return false, err
	}
	// A key typed during the live readiness check cannot approve a preview
	// the user has not seen. Check after writing, with canonical input off.
	if pending, err := t.pendingInput(); err != nil || pending {
		return false, err
	}
	deadline := time.Now().Add(2 * time.Minute)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		k, e := t.read(200)
		if e != nil {
			return false, e
		}
		if k != 0 {
			return k == 'y' && ctx.Err() == nil, nil
		}
	}
	return false, ctx.Err()
}
