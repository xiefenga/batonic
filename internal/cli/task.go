package cli

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/daemon"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func taskCommand() *cobra.Command {
	return taskCommands(controlEndpoint, openLink)
}

type taskEndpoint interface {
	SupportsControls(context.Context, string) bool
	SupportsMessages(context.Context, string) bool
	CanRetry(context.Context, string, ipc.Control) bool
	Retry(context.Context, string, ipc.Control) (ipc.RetryResult, error)
	Apply(context.Context, string, ipc.Control) error
}

func taskCommands(endpoint taskEndpoint, open func(context.Context, string) error) *cobra.Command {
	root := &cobra.Command{Use: "task", Short: "Inspect or control a registered task", RunE: func(*cobra.Command, []string) error { return errInvalidArguments }}
	root.AddCommand(messageCommand(), mergeCommand(), changeCommand(true))
	var grantLive bool
	grant := &cobra.Command{
		Use: "grant-repair PROJECT.ISSUE.TASK.VERSION", Short: "Confirm one additional repair for the exact task snapshot", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return exactControl(cmd, endpoint, args[0], grantLive) },
	}
	grant.Flags().BoolVar(&grantLive, "live", false, "Require the running foreground daemon")
	root.AddCommand(grant)
	root.SetHelpTemplate("Usage:\n  batonic task show|open|pause|resume|cancel|retry ISSUE [--project PATH]\n  batonic task auto-merge ISSUE [--off] (interactive, running daemon required)\n  batonic task merge ISSUE (interactive, running daemon required)\n  batonic task message ISSUE TEXT|--stdin [--project PATH]\n  batonic task pause|resume|cancel|retry|grant-repair PROJECT.ISSUE.TASK.VERSION [--live]\n\nCancellation is permanent. Use cancel ISSUE --yes for noninteractive confirmation. Exact-key retry requires the daemon. Offline retry by issue number is limited to startup recovery.\n")
	for _, action := range []string{"show", "open", "pause", "resume", "cancel", "retry"} {
		var live, yes bool
		var path string
		control := action == "pause" || action == "resume" || action == "cancel" || action == "retry"
		cmd := &cobra.Command{Use: action + " ISSUE", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			if !strings.Contains(args[0], ".") {
				n, err := strconv.ParseInt(args[0], 10, 64)
				if err != nil || n <= 0 || strconv.FormatInt(n, 10) != args[0] {
					return registrationFailure("Specify a positive issue number.")
				}
				return issueCommand(cmd, endpoint, open, path, n, live, yes)
			}
			if !control || cmd.Flags().Changed("project") || cmd.Flags().Changed("yes") {
				return errInvalidArguments
			}
			return exactControl(cmd, endpoint, args[0], live)
		}}
		cmd.Flags().StringVar(&path, "project", ".", "Registered checkout or subdirectory")
		if control {
			cmd.Use = action + " ISSUE|PROJECT.ISSUE.TASK.VERSION"
			cmd.Flags().BoolVar(&live, "live", false, "Require the running foreground daemon")
		}
		if action == "cancel" {
			cmd.Flags().BoolVar(&yes, "yes", false, "Confirm permanent cancellation by issue number")
		}
		cmd.SetHelpTemplate("Usage:\n  {{.UseLine}}\n\n{{.LocalFlags.FlagUsages}}")
		root.AddCommand(cmd)
	}
	return root
}

func liveRetry(cmd *cobra.Command, endpoint taskEndpoint, home string, c ipc.Control) error {
	r, err := endpoint.Retry(cmd.Context(), home, c)
	if errors.Is(err, ipc.ErrRefused) {
		return registrationFailure("Retry refused. Refresh 'batonic status --issue N'. Check project enablement, pause, authorization, settings and confirmed process exit. Cancelled tasks, uncertain writes and completed missing reviews cannot be retried online.")
	}
	if err != nil {
		return registrationFailure(fmt.Sprintf("Retry not confirmed. Check the daemon and 'batonic status --issue %d' before replaying the same key %d.%d.%d.%d.", c.Issue, c.Project, c.Issue, c.Task, c.Version))
	}
	outcome := "accepted"
	if r.Queued {
		outcome = "already queued"
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", r.Step, outcome)
	return err
}

func exactControl(cmd *cobra.Command, endpoint taskEndpoint, key string, live bool) error {
	c, err := ipc.ParseControl(cmd.Name(), key)
	if err != nil {
		return registrationFailure("Copy the exact control key from 'batonic status --issue N'.")
	}
	if c.Action == "grant-repair" {
		yes, e := confirmGrant(cmd, c)
		if e != nil || !yes {
			return e
		}
	}
	home, err := config.Home()
	if err != nil {
		return registrationFailure("Check BATONIC_HOME.")
	}
	if live || c.Action == "retry" {
		if c.Action == "retry" {
			return liveRetry(cmd, endpoint, home, c)
		}
		err = endpoint.Apply(cmd.Context(), home, c)
	} else {
		err = withPollingStore(cmd, func(db *store.Store, home string) error {
			return daemon.Control(cmd.Context(), db, home, c, preparePoll)
		})
	}
	if err != nil {
		return registrationFailure("Control not confirmed. Check 'batonic status --issue N' before retrying. Use --live with the daemon. Resume requires an enabled project and current authorization, revision and sessions. Safety blocks require manual recovery.")
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), controlNotice(cmd.Context(), home, c, "Task control recorded. Check status for shutdown and any remaining blocks."))
	return err
}

// Read the exact task after a successful control, including cancelled tasks
// that no longer appear in the default dashboard.
func controlNotice(ctx context.Context, home string, c ipc.Control, success string) string {
	if c.Action != "pause" && c.Action != "cancel" {
		return success
	}
	rows, err := store.ReadStatus(ctx, home, true, c.Issue)
	if err != nil {
		rows = nil
	}
	return withdrawalNotice(c, rows, success)
}

func withdrawalNotice(c ipc.Control, rows []store.TaskStatus, success string) string {
	for _, t := range rows {
		if t.ProjectID != c.Project || t.Issue != c.Issue || t.ID != c.Task {
			continue
		}
		switch t.MergeState {
		case "withdrawal unconfirmed":
			return "Completed locally. Merge removal unconfirmed. Check the platform immediately."
		case "already merged", "merged":
			return "Completed locally. The change already merged."
		case "withdrawn":
			return "Completed locally. Automatic merge withdrawn."
		default:
			return success
		}
	}
	return "Completed locally. Merge status unavailable. Check the platform."
}

func issueCommand(cmd *cobra.Command, endpoint taskEndpoint, open func(context.Context, string) error, path string, issue int64, live, yes bool) error {
	ctx := cmd.Context()
	home, err := config.Home()
	if err != nil {
		return registrationFailure("Check BATONIC_HOME.")
	}
	root, _, err := checkoutRoot(ctx, path)
	if err != nil {
		return err
	}
	t, p, err := store.ReadCheckoutTask(ctx, home, root, issue)
	if err != nil {
		return registrationFailure("No unique task in this registered checkout. Check --project and the issue number.")
	}
	if cmd.Name() == "open" {
		link, _ := taskLink(t)
		if link == "" || open(ctx, link) != nil {
			return registrationFailure("Could not open a verified task link. Check registration and the default browser.")
		}
		return nil
	}
	controls := taskControls(t, []store.ProjectStatus{p}, false)
	retryKey := ipc.Control{Action: "retry", Project: t.ProjectID, Issue: t.Issue, Task: t.ID, Version: t.Version}
	retryCandidate := p.Enabled && !t.Paused && !t.Cancelled && t.Phase != "Done"
	var selected taskAction
	for _, a := range controls {
		if a.control.Action == cmd.Name() {
			selected = a
		}
	}
	switch cmd.Name() {
	case "show":
	case "retry":
		if !retryCandidate {
			return registrationFailure("Retry unavailable. Check project enablement and 'batonic status --once --issue N'.")
		}
	default:
		if selected.control.Task == 0 {
			return registrationFailure("Control unavailable. Check task state and project enablement.")
		}
		if cmd.Name() == "cancel" && !yes && !confirmTaskCancel(cmd, selected) {
			return registrationFailure("No cancellation recorded. Confirm in a terminal or use --yes for permanent cancellation.")
		}
	}

	// Only acquiring the account lock establishes offline access. Never
	// switch transports after probing or sending to the daemon.
	offline := false
	if !live {
		if lock, e := acquirePollingLock(); e == nil {
			defer func() { _ = lock.Close() }()
			offline = true
		}
	}
	var retry daemon.Resume
	var canRetry bool
	if offline && (cmd.Name() == "show" || cmd.Name() == "retry") {
		retry, canRetry = taskRetry(t, p.Enabled)
		if cmd.Name() == "retry" && !canRetry {
			return registrationFailure("No eligible offline startup retry. Check 'batonic status --once --issue N'.")
		}
	}
	available := offline || cmd.Name() == "retry" || endpoint.SupportsControls(ctx, home)
	if cmd.Name() == "show" {
		if !offline && retryCandidate {
			canRetry = endpoint.CanRetry(ctx, home, retryKey)
		}
		message := false
		if !offline && p.Enabled && t.Status == "running" {
			settings, e := config.Load(home, p.ID)
			message = e == nil && store.MessageAvailable(ctx, home, t, settings.Execution.MaxTurns) && endpoint.SupportsMessages(ctx, home)
		}
		return showTask(cmd, t, p, controls, available, canRetry, message)
	}
	if !available {
		return registrationFailure("Account lock unavailable and no verified control handler. Check daemon status and BATONIC_HOME.")
	}
	current, projectNow, err := store.ReadCheckoutTask(ctx, home, root, issue)
	if err != nil || projectNow != p || !reflect.DeepEqual(current, t) || ctx.Err() != nil {
		return registrationFailure("Stale selection. Inspect the task again.")
	}
	if offline {
		db, e := store.Open(ctx, home)
		if e != nil {
			return registrationFailure("Check the Batonic home and database version.")
		}
		defer func() { _ = db.Close() }()
		if cmd.Name() == "retry" {
			return pollRegistered(cmd, db, home, root, issue, retry)
		}
		err = daemon.Control(ctx, db, home, selected.control, preparePoll)
	} else {
		if cmd.Name() == "retry" {
			return liveRetry(cmd, endpoint, home, retryKey)
		}
		err = endpoint.Apply(ctx, home, selected.control)
	}
	switch {
	case errors.Is(err, ipc.ErrRefused), errors.Is(err, store.ErrStale):
		return registrationFailure("Control refused. Check task version, authorization and project state.")
	case err != nil:
		return registrationFailure("Unknown outcome. Check task status before retrying.")
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), controlNotice(ctx, home, selected.control, "Task control recorded. Check status for shutdown and any remaining blocks."))
	return err
}

func showTask(cmd *cobra.Command, t store.TaskStatus, p store.ProjectStatus, controls []taskAction, available, canRetry, message bool) error {
	var names []string
	if link, _ := taskLink(t); link != "" {
		names = append(names, "open")
	}
	if available {
		for _, a := range controls {
			if a.key == 'a' {
				names = append(names, "auto-merge")
				continue
			}
			names = append(names, a.control.Action)
		}
	}
	if canRetry {
		names = append(names, "retry")
	}
	if message {
		names = append(names, "message")
	}
	if len(names) == 0 {
		names = append(names, "none")
	}
	d := dashboard{}
	state := d.phase(t)
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s #%d  Phase: %s (%s)\nReason: %s\nNext: %s\nProject enabled: %t\nControls: %s\n", project(t.Host, t.Repository), t.Issue, statusValue(t.Phase), state.label, statusValue(t.Reason), state.next, p.Enabled, strings.Join(names, ", "))
	return err
}

func taskRetry(t store.TaskStatus, enabled bool) (daemon.Resume, bool) {
	if !enabled || t.Paused || t.Cancelled || t.Phase != "Blocked" || t.Status != "blocked" || !startupRetry(t) || t.ResumeSession {
		return daemon.Resume{}, false
	}
	if t.Reason == store.StartupFetch && time.Now().UnixNano() < t.FetchProviderUntil {
		return daemon.Resume{}, false
	}
	if t.PullRequest > 0 && t.Revision != t.HeadSHA || t.Role == "Reviewer" && t.PullRequest <= 0 {
		return daemon.Resume{}, false
	}
	flag := "retry-review"
	switch t.Role {
	case "Coder":
		flag = "retry-coding"
		if t.PullRequest > 0 {
			flag = "retry-repair"
		}
	case "Reviewer":
	default:
		return daemon.Resume{}, false
	}
	r, err := parseRecovery(flag, fmt.Sprintf("%d.%d@%s", t.RunID, t.Version, t.Revision), t.Issue)
	return r, err == nil
}

func confirmTaskCancel(cmd *cobra.Command, a taskAction) bool {
	term, ok := statusTerminal(cmd.InOrStdin(), cmd.ErrOrStderr(), false)
	return ok && confirmCancellation(cmd.Context(), term, a)
}

func confirmCancellation(ctx context.Context, term screen, a taskAction) bool {
	if term.write(a.prompt()+"\nPress y to confirm permanent cancellation, any other key to abort.\n") != nil {
		return false
	}
	restore, err := term.enter()
	if err != nil {
		return false
	}
	var key rune
	for key == 0 && err == nil && ctx.Err() == nil {
		key, err = term.read(100)
	}
	return restore() == nil && err == nil && key == 'y' && ctx.Err() == nil
}

func grantSummary(g store.GrantStatus) string {
	if g.Grants == 0 {
		return ""
	}
	retired := g.Grants - g.GrantsUsed
	pending := ""
	if g.GrantPending {
		retired--
		pending = ", 1 pending"
	}
	return fmt.Sprintf("  repair grants %d (%d used, %d retired%s)", g.Grants, g.GrantsUsed, retired, pending)
}

func confirmGrant(cmd *cobra.Command, c ipc.Control) (bool, error) {
	term, ok := statusTerminal(cmd.InOrStdin(), cmd.OutOrStdout(), false)
	if !ok {
		return false, registrationFailure("Use an interactive terminal to confirm a repair grant.")
	}
	home, err := config.Home()
	if err != nil {
		return false, registrationFailure("Check BATONIC_HOME.")
	}
	data, err := store.ReadDashboard(cmd.Context(), home, c.Issue)
	if err != nil {
		return false, registrationFailure("Check local task status.")
	}
	snapshot := update{data: data, online: true, controls: true, at: time.Now()}
	for _, t := range data.Tasks {
		for _, a := range snapshot.controlsFor(t) {
			if a.control == c {
				if err = term.write(a.prompt() + "\nPress y to grant one repair, Esc to decline.\n"); err != nil {
					return false, err
				}
				restore, err := term.enter()
				if err != nil {
					return false, err
				}
				for {
					k, e := term.readGrant(200)
					if k != 0 || e != nil || cmd.Context().Err() != nil {
						return k == 'y', errors.Join(e, cmd.Context().Err(), restore())
					}
				}
			}
		}
	}
	return false, registrationFailure("No verified repair grant available for this key. Check status after polling.")
}
