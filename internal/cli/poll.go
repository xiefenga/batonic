package cli

import (
	"encoding/hex"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/daemon"
	"github.com/xiefenga/batonic/internal/store"
)

func pollCommand() *cobra.Command {
	var number int64
	var review, coding string
	var resume daemon.Resume
	cmd := &cobra.Command{Use: "poll <path>", Short: "Run one coding or review pass in a registered GitHub project",
		Args: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("resume-review") || cmd.Flags().Changed("resume-coding") {
				value := review
				if cmd.Flags().Changed("resume-coding") {
					value = coding
					resume.Coding = true
				}
				id, sha, _ := strings.Cut(value, "@")
				n, err := strconv.ParseInt(id, 10, 64)
				if _, bad := hex.DecodeString(sha); bad != nil || len(sha) != 40 || number <= 0 || err != nil || n <= 0 {
					return registrationFailure("Specify --issue and a resume flag with RUN_ID@FULL_SHA.")
				}
				resume.Run, resume.SHA = n, sha
			}
			if len(args) != 1 || cmd.Flags().Changed("issue") && number <= 0 {
				return registrationFailure("Specify a registered checkout and an optional positive --issue number.")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return pollProject(cmd, args[0], number, resume) },
	}
	cmd.SetHelpTemplate("Usage:\n  batonic project poll <path> [--issue number [--resume-review RUN_ID@SHA | --resume-coding RUN_ID@SHA]]\n\nRun one pass for eligible issues and tracked PRs. This can publish reviews, push branches and open PRs. Use only trusted projects.\n\n{{.LocalFlags.FlagUsages}}")
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return registrationFailure("Check flags with 'batonic project poll --help'.")
	})
	cmd.Flags().Int64Var(&number, "issue", 0, "Limit polling to one issue and verify all triggers")
	cmd.Flags().StringVar(&review, "resume-review", "", "Resume only an interrupted review at this exact head")
	cmd.Flags().StringVar(&coding, "resume-coding", "", "Resume an interrupted implementation at a clean detached baseline")
	cmd.MarkFlagsMutuallyExclusive("resume-review", "resume-coding")
	return cmd
}

func pollProject(cmd *cobra.Command, path string, number int64, resume daemon.Resume) error {
	ctx := cmd.Context()
	checkout, err := inspectCheckout(ctx, path)
	if err != nil {
		return err
	}
	home, err := config.Home()
	if err != nil {
		return registrationFailure("Set BATONIC_HOME to an absolute directory.")
	}
	db, err := store.Open(ctx, home)
	if err != nil {
		return registrationFailure("Check the Batonic home and database version.")
	}
	defer func() { _ = db.Close() }()
	p, err := db.Find(ctx, checkout.path)
	if err != nil || !strings.EqualFold(p.Repository, checkout.repository) || checkout.name != p.AuthorName || checkout.email != p.AuthorEmail {
		return registrationFailure("Check the registered project, Git remote and author identity before polling.")
	}
	cfg, err := config.Load(home, p.ID)
	if err != nil {
		return registrationFailure("Check global and project configuration before polling.")
	}
	if _, err := exec.LookPath(cfg.Agents[cfg.Coding.Agent].Command); err != nil {
		return registrationFailure("Install the configured coding agent or check config.yaml.")
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return registrationFailure("Install the GitHub CLI (gh) and add it to PATH.")
	}
	if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Check target branch protections separately. Human-only merging is unverified."); err != nil {
		return err
	}
	results, err := daemon.Poll(ctx, db, p, home, cfg, number, resume)
	failed := false
	for _, r := range results {
		detail := taskDetail(r)
		if r.Phase == "Blocked" {
			failed = true
		}
		if _, writeErr := fmt.Fprintf(cmd.OutOrStdout(), "#%d %s\n", r.Issue, strings.TrimSpace(r.Phase+" "+detail)); writeErr != nil {
			return writeErr
		}
	}
	if err != nil {
		return registrationFailure("Polling failed. Check the registration, keychain, network and task state.")
	}
	if failed {
		return registrationFailure("Task blocked. Inspect the issue, workspace and GitHub before further writes.")
	}
	return nil
}

func taskDetail(r daemon.Result) string {
	var parts []string
	if r.InterruptedRun > 0 {
		parts = append(parts, fmt.Sprintf("run=%d", r.InterruptedRun))
	}
	if r.PullRequest > 0 {
		parts = append(parts, fmt.Sprintf("PR #%d", r.PullRequest))
	}
	if r.Reason != "" {
		parts = append(parts, r.Reason)
	}
	if r.Verdict != "" {
		parts = append(parts, "review="+r.Verdict)
	}
	if r.CI != "" {
		parts = append(parts, "ci="+r.CI)
	}
	if r.OpenThreads > 0 {
		parts = append(parts, fmt.Sprintf("open_threads=%d", r.OpenThreads))
	}
	if r.Rounds > 0 {
		parts = append(parts, fmt.Sprintf("repairs=%d", r.Rounds))
	}
	if r.IssueState != "" {
		parts = append(parts, "issue="+r.IssueState)
	}
	if r.Cleanup != "" {
		parts = append(parts, r.Cleanup)
	}
	return strings.Join(parts, " ")
}
