package cli

import (
	"bufio"
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/daemon"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

const grantUnavailable = "Cannot verify a current repair-limit block. Check the control key, enabled project, process exit, revision and findings."
const grantUnknown = "Grant not confirmed. Check status before retrying."
const grantAccepted = "One repair authorized. The next poll will recheck eligibility."

func grantCandidate(t store.TaskStatus) bool {
	return t.Phase == "Blocked" && t.Reason == "repair_limit" && !t.Paused && !t.Cancelled && t.PullRequest > 0
}

func grantPrompt(t store.TaskStatus) string {
	label := "PR #"
	if t.GitLab {
		label = "MR !"
	}
	return fmt.Sprintf("%s/%s #%d  %s%d\nRepairs used %d. Grant one extra round (round %d)?", statusValue(t.Host), statusValue(t.Repository), t.Issue, label, t.PullRequest, t.RepairRounds, t.RepairRounds+1)
}

func grantCommand() *cobra.Command {
	var live bool
	cmd := &cobra.Command{Use: "grant-repair PROJECT.ISSUE.TASK.VERSION", Short: "Check eligibility and confirm one extra repair", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := ipc.ParseControl("check-repair", args[0])
		if err != nil {
			return errInvalidArguments
		}
		home, err := config.Home()
		if err != nil {
			return registrationFailure("Check BATONIC_HOME.")
		}
		ctx := cmd.Context()
		tasks, err := store.ReadStatus(ctx, home, true, c.Issue)
		if err != nil {
			return registrationFailure(grantUnavailable)
		}
		for _, t := range tasks {
			if t.ProjectID != c.Project || t.ID != c.Task || t.Version != c.Version || !grantCandidate(t) {
				continue
			}
			if live {
				c.Snapshot, err = controlEndpoint.RepairPreview(ctx, home, c)
			} else {
				err = withPollingStore(cmd, func(db *store.Store, home string) error {
					var e error
					c.Snapshot, e = daemon.RepairPreview(ctx, db, home, c, preparePoll)
					return e
				})
			}
			if err != nil || c.Snapshot == "" {
				return registrationFailure(grantUnavailable)
			}
			yes, err := confirmGrant(cmd, t)
			if err != nil || !yes {
				return err
			}
			c.Action = "grant-repair"
			if live {
				err = controlEndpoint.Apply(ctx, home, c)
			} else {
				err = withPollingStore(cmd, func(db *store.Store, home string) error { return daemon.Control(ctx, db, home, c, preparePoll) })
			}
			if err != nil {
				return registrationFailure(grantUnknown)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), grantAccepted)
			return err
		}
		return registrationFailure(grantUnavailable)
	}}
	cmd.Flags().BoolVar(&live, "live", false, "Use the running daemon for both checks")
	return cmd
}

func confirmGrant(cmd *cobra.Command, t store.TaskStatus) (bool, error) {
	in, out := cmd.InOrStdin(), cmd.OutOrStdout()
	if _, err := fmt.Fprintln(out, grantPrompt(t), "[Y to confirm, Esc to decline]"); err != nil {
		return false, err
	}
	if term, ok := statusTerminal(in, out, false); ok {
		restore, err := term.enter()
		if err != nil {
			return false, err
		}
		key, err := readDecision(cmd.Context(), term)
		if e := restore(); e != nil {
			return false, e
		}
		return key == 'Y', err
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	return err == nil && strings.TrimSuffix(line, "\n") == "Y", nil
}

func readDecision(ctx context.Context, t screen) (rune, error) {
	for ctx.Err() == nil {
		k, err := t.read(200)
		if k != 0 || err != nil {
			return k, err
		}
	}
	return 0, ctx.Err()
}

// Keep the selected version fixed while waiting for an explicit decision.
// Never accept a confirmation if the proposal cannot fit on screen.
func dashboardGrant(ctx context.Context, t screen, home string, task store.TaskStatus) error {
	c := ipc.Control{Action: "check-repair", Project: task.ProjectID, Issue: task.Issue, Task: task.ID, Version: task.Version}
	snapshot, err := controlEndpoint.RepairPreview(ctx, home, c)
	message := grantUnavailable
	if err == nil {
		w, h, err := t.size()
		if err != nil {
			return err
		}
		prompt := grantPrompt(task) + "\nY to confirm, Esc to decline"
		for _, line := range strings.Split(prompt, "\n") {
			if part, _ := fit(line, w-1); h < 4 || part != line {
				return t.write("\x1b[2J\x1b[HEnlarge the terminal to confirm.")
			}
		}
		if err = t.write("\x1b[2J\x1b[H" + strings.ReplaceAll(prompt, "\n", "\r\n")); err != nil {
			return err
		}
		key, err := readDecision(ctx, t)
		if err != nil || key != 'Y' {
			return err
		}
		c.Action, c.Snapshot = "grant-repair", snapshot
		message = grantAccepted
		if controlEndpoint.Apply(ctx, home, c) != nil {
			message = grantUnknown
		}
	}
	if err := t.write("\x1b[2J\x1b[H" + message + "\r\nPress any key to return."); err != nil {
		return err
	}
	_, err = readDecision(ctx, t)
	return err
}
