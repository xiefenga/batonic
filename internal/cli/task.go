package cli

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/daemon"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
	"github.com/xiefenga/batonic/internal/store"
)

type liveControl func(context.Context, string, ipc.Control) error

func taskCommand(open func(context.Context, string) error, apply liveControl) *cobra.Command {
	root := &cobra.Command{Use: "task", Short: "Inspect and control tasks in a registered checkout", RunE: func(*cobra.Command, []string) error { return errInvalidArguments }}
	root.SetHelpTemplate("Usage:\n  batonic task show|open|pause|resume|cancel|retry ISSUE [--project PATH]\n  batonic task pause|resume|cancel PROJECT.ISSUE.TASK.VERSION [--live]\n\nCancellation is permanent. Use --yes to confirm by issue number without a terminal. Retry requires exclusive polling access and may publish changes.\n")
	for _, action := range []string{"show", "open", "pause", "resume", "cancel", "retry"} {
		var path string
		var live, yes bool
		control := action == "pause" || action == "resume" || action == "cancel"
		cmd := &cobra.Command{Use: action + " ISSUE", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			home, err := config.Home()
			if err != nil {
				return registrationFailure("Check BATONIC_HOME.")
			}
			if control && strings.Contains(args[0], ".") {
				c, err := ipc.ParseControl(action, args[0])
				if err != nil || cmd.Flags().Changed("project") {
					return registrationFailure("Use an exact control key without --project, or specify an issue number.")
				}
				return sendControl(cmd, home, c, live, false, apply)
			}
			issue, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil || issue <= 0 || strconv.FormatInt(issue, 10) != args[0] {
				return registrationFailure("Specify a positive issue number.")
			}
			checkout, _, err := checkoutRoot(ctx, path)
			if err != nil {
				return err
			}
			t, err := store.ReadTaskTarget(ctx, home, checkout, issue)
			if err != nil {
				return registrationFailure("Cannot identify one task here. Check BATONIC_HOME, the issue number and --project PATH for the registered checkout.")
			}
			switch action {
			case "show":
				return showTask(cmd, t)
			case "open":
				url := taskURL(t)
				if url == "" || open(ctx, url) != nil {
					return registrationFailure("Cannot open this task. Check the registration and default browser.")
				}
				return nil
			case "retry":
				return retryTask(cmd, home, checkout, t)
			case "cancel":
				if !yes && !confirmCancel(cmd, t) {
					return registrationFailure("Cancellation not confirmed. Use --yes to confirm permanent cancellation.")
				}
			}
			c := ipc.Control{Action: action, Project: t.ProjectID, Issue: t.Issue, Task: t.ID, Version: t.Version}
			return sendControl(cmd, home, c, live, true, apply)
		}}
		cmd.Flags().StringVar(&path, "project", ".", "Registered checkout or subdirectory")
		if control {
			cmd.Flags().BoolVar(&live, "live", false, "Require the running daemon")
		}
		if action == "cancel" {
			cmd.Flags().BoolVar(&yes, "yes", false, "Confirm permanent cancellation")
		}
		root.AddCommand(cmd)
	}
	return root
}

func confirmCancel(cmd *cobra.Command, t store.TaskTarget) bool {
	if _, ok := statusTerminal(cmd.InOrStdin(), cmd.ErrOrStderr(), false); !ok {
		return false
	}
	if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Permanently cancel %s#%d? Type yes to confirm: ", project(t.Host, t.Repository), t.Issue); err != nil {
		return false
	}
	answer, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	return err == nil && strings.TrimSpace(answer) == "yes"
}

func sendControl(cmd *cobra.Command, home string, c ipc.Control, live, auto bool, apply liveControl) error {
	// Decide before making any IPC request. A lost reply can mean the write succeeded.
	offline := func(db *store.Store, lockedHome string) error {
		if lockedHome != home {
			return store.ErrStale
		}
		return daemon.Control(cmd.Context(), db, home, c, preparePoll)
	}
	var err error
	switch {
	case live:
		err = apply(cmd.Context(), home, c)
	case !auto:
		err = withPollingStore(cmd, offline)
	default:
		lock, e := acquirePollingLock()
		if e != nil {
			err = apply(cmd.Context(), home, c)
		} else {
			defer func() { _ = lock.Close() }()
			err = withLockedStore(cmd, offline)
		}
	}
	if err != nil {
		return registrationFailure("Control not confirmed. Check 'batonic status --once --issue N' before retrying. Exact keys require --live with the daemon. Resume requires an enabled project and current authorization, revision and sessions.")
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), "Task control recorded. Check status for shutdown and any remaining blocks.")
	return err
}

func startupRetry(t store.TaskStatus) (daemon.Resume, bool) {
	if t.Phase != "Blocked" || t.Status != "blocked" || t.Paused || t.Cancelled || t.ResumeSession || !retryAvailable(t) {
		return daemon.Resume{}, false
	}
	flag := "retry-review"
	switch {
	case t.Role == "Coder" && t.PullRequest > 0:
		flag = "retry-repair"
	case t.Role == "Coder" && t.PullRequest == 0:
		flag = "retry-coding"
	case t.Role == "Reviewer" && t.PullRequest > 0:
	default:
		return daemon.Resume{}, false
	}
	if t.PullRequest > 0 && t.HeadSHA != t.Revision {
		return daemon.Resume{}, false
	}
	r, err := parseRecovery(flag, fmt.Sprintf("%d.%d@%s", t.RunID, t.Version, t.Revision), t.Issue)
	return r, err == nil
}

func retryTask(cmd *cobra.Command, home, path string, t store.TaskTarget) error {
	r, ok := startupRetry(t.TaskStatus)
	if !ok || !t.Enabled {
		return registrationFailure("Retry requires an enabled project and a blocked startup. Check 'batonic status --once --issue N' for recovery options.")
	}
	lock, err := acquirePollingLock()
	if err != nil {
		return registrationFailure("Live retry is unavailable. Retry requires exclusive polling access.")
	}
	defer func() { _ = lock.Close() }()
	return withLockedStore(cmd, func(db *store.Store, lockedHome string) error {
		current, err := store.ReadTaskTarget(cmd.Context(), lockedHome, path, t.Issue)
		next, valid := startupRetry(current.TaskStatus)
		if err != nil || home != lockedHome || !current.Enabled || current.ProjectID != t.ProjectID || current.ID != t.ID || !valid || next != r {
			return registrationFailure("Task changed. Inspect it again before retrying.")
		}
		return runPoll(cmd, db, home, path, t.Issue, r)
	})
}

func showTask(cmd *cobra.Command, t store.TaskTarget) error {
	next := (&dashboard{}).phase(t.TaskStatus).next
	if t.Reason == store.StartupFetch && !t.Paused && !t.Cancelled {
		if t.FetchDue == 0 {
			next = fetchAdvice(t.FetchCategory)
		}
	} else if t.Reason != "" || t.Cancelled {
		next = nextStep(t.Reason, t.Paused, t.Cancelled, t.GitLab)
	}
	controls := []string{"open"}
	if !t.Cancelled && t.Phase != "Done" {
		switch {
		case !t.Paused:
			controls = append(controls, "pause")
		case t.Enabled && t.Reason != "termination_unconfirmed" && (t.Phase != "Blocked" || retryAvailable(t.TaskStatus) || t.Reason == "interrupted"):
			controls = append(controls, "resume")
		}
		controls = append(controls, "cancel (permanent)")
		if _, ok := startupRetry(t.TaskStatus); ok && t.Enabled {
			controls = append(controls, "retry (offline)")
		}
		if !t.Enabled {
			next = "Project disabled. Enable polling before resume or retry. " + next
		}
	}
	phase := statusValue(t.Phase)
	if t.Cancelled {
		phase += " (cancelled)"
	} else if t.Paused {
		phase += " (paused)"
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s#%d  %s\nPhase: %s\nReason: %s\nNext: %s\nControls: %s\n", project(t.Host, t.Repository), t.Issue, change(t.TaskStatus), phase, statusValue(t.Reason), next, strings.Join(controls, ", "))
	return err
}

func taskURL(t store.TaskTarget) string {
	base := "https://github.com/" + t.Repository
	issue, change := "/issues/", "/pull/"
	if t.GitLab {
		p := gitlab.Project{Host: t.Host, Repository: t.Repository, AllowHTTP: t.AllowHTTP}
		if !p.ValidRepository() {
			return ""
		}
		base = t.Host + "/" + t.Repository
		issue, change = "/-/issues/", "/-/merge_requests/"
	} else if t.Host != "github.com" || t.Repository == "" || githubRepo(base+".git") != t.Repository {
		return ""
	}
	if t.PullRequest > 0 {
		return base + change + strconv.FormatInt(t.PullRequest, 10)
	}
	return base + issue + strconv.FormatInt(t.Issue, 10)
}

func openTaskURL(ctx context.Context, url string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.CommandContext(ctx, "open", url).Run()
	case "windows":
		return exec.CommandContext(ctx, "rundll32.exe", "url.dll,FileProtocolHandler", url).Run()
	default:
		return exec.CommandContext(ctx, "xdg-open", url).Run()
	}
}
