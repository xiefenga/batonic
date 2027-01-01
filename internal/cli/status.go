package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func statusCommand() *cobra.Command {
	var all, once, history bool
	var limit int
	var number string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show recorded local task and run progress",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return registrationFailure("Status takes no positional arguments. See 'batonic status --help'.")
			}
			var issue int64
			if cmd.Flags().Changed("issue") {
				n, err := strconv.ParseInt(number, 10, 64)
				if err != nil || n <= 0 {
					return registrationFailure("Specify a positive issue number with --issue.")
				}
				issue = n
			}
			home, err := config.Home()
			if err != nil {
				return registrationFailure("Set BATONIC_HOME to an absolute directory.")
			}
			if history {
				if all || limit < 1 || limit > 100 {
					return registrationFailure("Use --history with --limit 1 to 100 and omit --all.")
				}
				entries, err := store.ReadHistory(cmd.Context(), home, issue, limit)
				if err != nil {
					return registrationFailure("Cannot read local run history. Check BATONIC_HOME, database permissions and schema version.")
				}
				_, err = fmt.Fprint(cmd.OutOrStdout(), formatHistory(entries, liveActivity(cmd.Context())))
				return err
			}
			if cmd.Flags().Changed("limit") {
				return registrationFailure("Use --limit with --history.")
			}
			if term, ok := statusTerminal(cmd.InOrStdin(), cmd.OutOrStdout(), once); ok {
				return runDashboard(cmd.Context(), term, dashboard{home: home, theme: terminalTheme(), all: all || issue > 0, issue: issue}, func(ctx context.Context) update {
					at := time.Now()
					data, err := store.ReadDashboard(ctx, home, issue)
					reply, ipcErr := controlEndpoint.Call(ctx, "status")
					modes := make(map[int64]bool)
					for _, p := range data.Projects {
						if p.Enabled {
							modes[p.ID] = confirmEnabled(home, p.ID)
						}
					}
					return update{mergeEnabled: modes, data: data, online: ipcErr == nil, Activity: reply.Activity, failed: err != nil, at: at, controls: ipcErr == nil && controlEndpoint.SupportsControls(ctx, home)}
				})
			}
			tasks, err := store.ReadStatus(cmd.Context(), home, all, issue)
			if err != nil {
				return registrationFailure("Cannot read local status. Check BATONIC_HOME, database permissions and schema version.")
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), formatStatus(tasks, all, issue, liveActivity(cmd.Context())))
			return err
		},
	}
	cmd.SetHelpTemplate(`Usage:
  batonic status [--once] [--all] [--issue N]
  batonic status --history [--issue N] [--limit N]

Watch local progress every 2s on interactive terminals. Use 1/2/3 for
Tasks/Projects/Runs, ? for help and q to quit. Redirect either stream
or use --once for a single text snapshot.
Select a task and press ? for controls. In confirm mode, m previews a merge.
Space freezes the display. Only confirmed daemon prompts animate.
Snapshots match live prompts using local daemon activity.

{{.LocalFlags.FlagUsages}}`)
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return registrationFailure("Check flags with 'batonic status --help'.")
	})
	cmd.Flags().BoolVar(&history, "history", false, "Print redacted local run history, including finished tasks")
	cmd.Flags().IntVar(&limit, "limit", 20, "Maximum history rows (1 to 100)")
	cmd.Flags().BoolVar(&once, "once", false, "Print a single local snapshot")
	cmd.Flags().BoolVar(&all, "all", false, "Include completed and cancelled tasks")
	cmd.Flags().StringVar(&number, "issue", "", "Filter by issue (outside history, include control commands, workspaces and native session IDs) `N`")
	return cmd
}

func statusValue(value string) string {
	if value == "" {
		return "-"
	}
	if strings.IndexFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return strconv.Quote(value)
	}
	return value
}

func formatStatus(tasks []store.TaskStatus, all bool, issue int64, samples ...ipc.Activity) string {
	if len(tasks) == 0 {
		if issue > 0 {
			return fmt.Sprintf("No local tasks match issue #%d.\n", issue)
		}
		if all {
			return "No local tasks recorded.\n"
		}
		return "No unfinished local tasks.\n"
	}
	var out strings.Builder
	out.WriteString("Local snapshot. Only matching live samples confirm activity.\n")
	d := dashboard{all: all || issue > 0, theme: theme{ascii: true}}
	if len(samples) > 0 {
		d.Activity = samples[0]
		d.online = true
	}
	d.data.Tasks = tasks
	fmt.Fprintln(&out, d.table())
	for _, r := range d.rows {
		d.writeTask(&out, r, issue > 0)
	}
	return out.String()
}

func (d *dashboard) writeTask(out *strings.Builder, r dashboardRow, details bool) {
	t := *r.task
	fmt.Fprintf(out, "\n%s/%s#%d  %s", statusValue(t.Host), statusValue(t.Repository), t.Issue, statusValue(t.Phase))
	fmt.Fprintf(out, "  [%s]", r.state.label)
	if t.Cancelled {
		out.WriteString(" (cancelled)")
	} else if t.Paused {
		out.WriteString(" (paused)")
	}
	if t.PullRequest > 0 {
		label := "PR #"
		if t.GitLab {
			label = "MR !"
		}
		fmt.Fprintf(out, "  %s%d", label, t.PullRequest)
	}
	fmt.Fprintf(out, "  CI %s  repairs %d", statusValue(t.CIState), t.RepairRounds)
	out.WriteString(grantSummary(t.GrantStatus))
	fmt.Fprintf(out, "  Review %s", d.ui(review(t)))
	if t.Reason != "" {
		fmt.Fprintf(out, "  reason %s", statusValue(t.Reason))
	}
	if t.CIDetail != "" {
		fmt.Fprintf(out, "\n  CI checks: %s", statusValue(t.CIDetail))
	}
	if t.MergeState != "" {
		fmt.Fprintf(out, "\n  Merge request status: %s", statusValue(t.MergeState))
	}
	if t.RunID == 0 {
		out.WriteString("\n  No runs recorded\n")
	} else {
		fmt.Fprintf(out, "\n  Run %d  %s  %s  %s  started %s\n", t.RunID, statusValue(t.Role), statusValue(t.Agent), runState(t.Status, t.Activity, t.Reason, d.Activity), time.Unix(t.StartedAt, 0).UTC().Format(time.RFC3339))
	}
	if t.LastActivity > 0 {
		fmt.Fprintf(out, "  Last confirmed activity %s\n", time.Unix(t.LastActivity, 0).UTC().Format(time.RFC3339))
	}
	if details && t.ResumeRepair && !t.Paused && !t.Cancelled {
		fmt.Fprintf(out, "  Inspect and confirm edits before continuing: --issue %d --resume-repair %d.%d@%s\n", t.Issue, t.RunID, t.Version, statusValue(t.HeadSHA))
	}
	next := r.state.next
	scheduledFetch := t.Reason == store.StartupFetch && t.FetchDue > 0
	if t.Paused || t.Cancelled || (t.Reason != "" && !scheduledFetch) {
		next = nextStep(t.Reason, t.Paused, t.Cancelled, t.GitLab)
	}
	fmt.Fprintf(out, "  %s\n", next)
	if t.Mergeability == "clear" && t.Reason != "head_changed" {
		out.WriteString("  No merge conflict observed\n")
	}
	for _, action := range revisionActions(t) {
		fmt.Fprintf(out, "  %s\n", action)
	}
	if details {
		if link, _ := taskLink(t); t.PullRequest > 0 && link != "" {
			fmt.Fprintf(out, "  Change: %s\n", statusValue(link))
		}
		fmt.Fprintf(out, "  Head: %s\n", statusValue(t.HeadSHA))
		if events := d.events(t); len(events) > 1 {
			fmt.Fprintln(out, strings.Join(events, "\n"))
		}
		retry := startupRetry(t)
		if t.Reason == store.StartupFetch {
			fmt.Fprintf(out, "  %s\n", fetchAdvice(t.FetchCategory))
			if t.FetchDue > 0 {
				fmt.Fprintf(out, "  Automatic fetch retry %d on the first eligible poll at or after %s.\n", t.FetchAttempt+1, time.UnixMilli(t.FetchDue).UTC().Format(time.RFC3339Nano))
			} else if t.FetchCategory == "transport" {
				out.WriteString("  No automatic retries scheduled. Check the retry limit and current eligibility.\n")
			}
			if retry && !t.Paused && !t.Cancelled {
				out.WriteString("  Unverified local hint. Keep the recorded SHA. Batonic checks the live target and ancestry before retrying.\n")
			}
		}
		if t.Phase != "Done" && !t.Cancelled {
			key := fmt.Sprintf("%d.%d.%d.%d", t.ProjectID, t.Issue, t.ID, t.Version)
			fmt.Fprintf(out, "  Control key %s (add --live with daemon, cancel is permanent)\n", key)
			switch {
			case !t.Paused:
				if t.CanGrant {
					fmt.Fprintf(out, "  batonic task grant-repair %s\n", key)
				}
				fmt.Fprintf(out, "  batonic task pause %s\n", key)
			case !resumeAvailable(t):
				out.WriteString("  Manual recovery required before resume.\n")
			default:
				fmt.Fprintf(out, "  batonic task resume %s\n", key)
			}
			fmt.Fprintf(out, "  batonic task cancel %s\n", key)
		}
		if t.ResumeSession && t.Status == "blocked" && !t.Paused && !t.Cancelled {
			fmt.Fprintf(out, "  First prompt: --issue %d --resume-session %d.%d@%s\n", t.Issue, t.RunID, t.Version, statusValue(t.Revision))
		} else if retry && t.Status == "blocked" && !t.Paused && !t.Cancelled {
			flag := "--retry-review"
			if t.Role == "Coder" {
				flag = "--retry-coding"
				if t.PullRequest > 0 {
					flag = "--retry-repair"
				}
			}
			fmt.Fprintf(out, "  Startup retry: --issue %d %s %d.%d@%s\n", t.Issue, flag, t.RunID, t.Version, statusValue(t.Revision))
		}
		fmt.Fprintf(out, "  Workspace: %s\n  Coder session: %s\n  Reviewer session: %s\n", statusValue(t.Workspace), statusValue(t.CoderSession), statusValue(t.ReviewerSession))
	}
}

func startupRetry(t store.TaskStatus) bool {
	if t.Role == "Coder" && t.PullRequest > 0 {
		return t.RetryRepair
	}
	if t.Reason == store.StartupFetch {
		return t.FetchCategory != ""
	}
	return store.StartupFailure(t.Reason)
}

func resumeAvailable(t store.TaskStatus) bool {
	return t.Reason != "termination_unconfirmed" && (t.Phase != "Blocked" || t.Reason == "repair_limit" || startupRetry(t) || t.Reason == "interrupted")
}

func fetchAdvice(category string) string {
	switch category {
	case "transport":
		return "Temporary fetch transport failure. Check connectivity and provider availability."
	case "authentication":
		return "Fetch authentication failed. Check the registered Coder credential."
	case "permission":
		return "Fetch access denied. Check the Coder's repository access."
	case "missing":
		return "Repository or target ref unavailable. Verify the branch, repository and visibility."
	case "local":
		return "Local Git setup failed. Check Git installation, disk space and repository permissions."
	case "unknown":
		return "Unknown fetch failure. Inspect local Git setup and remote availability before retrying."
	default:
		return "Fetch exit evidence unavailable. Preserve the workspace for manual inspection."
	}
}
