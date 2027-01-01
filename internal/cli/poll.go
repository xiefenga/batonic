package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/daemon"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workspace"
)

func pollCommand() *cobra.Command {
	var number int64
	var value string
	var resume daemon.Resume
	cmd := &cobra.Command{Use: "poll <path>", Short: "Run one coding or review pass in a registered GitHub or GitLab project",
		Args: func(cmd *cobra.Command, args []string) error {
			for _, flag := range []string{"resume-coding", "resume-review", "retry-coding", "retry-review", "retry-repair", "resume-repair", "resume-session", "reauthorize-change"} {
				if !cmd.Flags().Changed(flag) {
					continue
				}
				var err error
				resume, err = parseRecovery(flag, value, number)
				if err != nil {
					return err
				}
			}
			if len(args) != 1 || cmd.Flags().Changed("issue") && number <= 0 {
				return registrationFailure("Specify a registered checkout and an optional positive --issue number.")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return pollProject(cmd, args[0], number, resume) },
	}
	cmd.SetHelpTemplate("Usage:\n  batonic project poll <path> [--issue number [--resume-review RUN_ID@SHA | --resume-coding RUN_ID@SHA | --retry-coding RUN_ID.VERSION@SHA | --retry-review RUN_ID.VERSION@SHA | --retry-repair RUN_ID.VERSION@SHA | --resume-repair RUN_ID.VERSION@SHA | --resume-session RUN_ID.VERSION@SHA | --reauthorize-change RUN_ID.VERSION@SHA:BRANCH]]\n\nRun one pass for eligible issues and tracked PRs or MRs. This can publish reviews, push branches and open PRs or MRs. Use only trusted projects.\n\n{{.LocalFlags.FlagUsages}}")
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return registrationFailure("Check flags with 'batonic project poll --help'.")
	})
	cmd.Flags().Int64Var(&number, "issue", 0, "Limit polling to one issue and verify all triggers")
	cmd.Flags().StringVar(&value, "resume-review", "", "Continue an interrupted review or one with new owner evidence, or start a fresh uncertain GitLab review at this exact head")
	cmd.Flags().StringVar(&value, "resume-coding", "", "Resume a detached baseline (RUN_ID@SHA) or unpublished commit (RUN_ID.VERSION@SHA:BRANCH)")
	cmd.Flags().StringVar(&value, "retry-coding", "", "Retry initial Coder startup with RUN_ID.VERSION@BASE_SHA")
	cmd.Flags().StringVar(&value, "retry-review", "", "Retry Reviewer startup with RUN_ID.VERSION@HEAD_SHA")
	cmd.Flags().StringVar(&value, "retry-repair", "", "Retry opening the original repair session with RUN_ID.VERSION@HEAD_SHA")
	cmd.Flags().StringVar(&value, "resume-repair", "", "Confirm ownership of local edits and continue interrupted repair RUN_ID.VERSION@HEAD_SHA")
	cmd.Flags().StringVar(&value, "resume-session", "", "Restore a saved session before its first prompt with RUN_ID.VERSION@SHA")
	cmd.Flags().StringVar(&value, "reauthorize-change", "", "Explicitly reauthorize a legacy authorization block for an existing open change only (RUN_ID.VERSION@SHA:BRANCH)")
	cmd.MarkFlagsMutuallyExclusive("resume-review", "resume-coding", "retry-coding", "retry-review", "retry-repair", "resume-repair", "resume-session", "reauthorize-change")
	return cmd
}

func parseRecovery(flag, value string, issue int64) (daemon.Resume, error) {
	var r daemon.Resume
	r.ContinueRepair = flag == "resume-repair"
	r.Repair = flag == "retry-repair"
	r.Coding = strings.HasSuffix(flag, "-coding")
	id, sha, _ := strings.Cut(value, "@")
	format := "RUN_ID@FULL_SHA"
	r.Session = flag == "resume-session"
	r.Reauthorize = flag == "reauthorize-change"
	if r.Reauthorize || flag == "resume-coding" && strings.Contains(id, ".") {
		sha, r.Branch, _ = strings.Cut(sha, ":")
		if r.Branch == "" {
			return r, registrationFailure("Specify --" + flag + " RUN_ID.VERSION@FULL_SHA:BRANCH.")
		}
	}
	if r.ContinueRepair || r.Branch != "" || r.Session || strings.HasPrefix(flag, "retry-") {
		format = "RUN_ID.VERSION@FULL_SHA"
		run, version, _ := strings.Cut(id, ".")
		n, err := strconv.ParseInt(version, 10, 64)
		if err != nil || n <= 0 {
			return r, registrationFailure("Specify --issue and --" + flag + " " + format + ".")
		}
		r.Version, id = n, run
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if _, bad := hex.DecodeString(sha); bad != nil || len(sha) != 40 || issue <= 0 || err != nil || n <= 0 {
		return r, registrationFailure("Specify --issue and --" + flag + " " + format + ".")
	}
	r.Run, r.SHA = n, sha
	return r, nil
}

func pollProject(cmd *cobra.Command, path string, number int64, resume daemon.Resume) error {
	return withPollingStore(cmd, func(db *store.Store, home string) error {
		ctx := cmd.Context()
		root, _, err := checkoutRoot(ctx, path)
		if err != nil {
			return err
		}
		return pollRegistered(cmd, db, home, root, number, resume)
	})
}

func pollRegistered(cmd *cobra.Command, db *store.Store, home, root string, number int64, resume daemon.Resume) error {
	ctx := cmd.Context()
	target, err := preparePoll(ctx, db, home, root)
	if err != nil {
		return err
	}
	p, lab, cfg := target.GitHub, target.GitLab, target.Settings
	if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Check target branch protections separately. Human-only merging is unverified."); err != nil {
		return err
	}
	var results []daemon.Result
	if lab.ID != 0 {
		if lab.AllowHTTP {
			if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Warning: HTTP exposes GitLab tokens and code in cleartext."); err != nil {
				return err
			}
		}
		results, err = daemon.PollGitLab(ctx, db, lab, home, cfg, number, resume)
	} else {
		results, err = daemon.Poll(ctx, db, p, home, cfg, number, resume)
	}
	failed := false
	for _, r := range results {
		detail := taskDetail(r, lab.ID != 0)
		if r.Phase == "Blocked" {
			failed = true
		}
		if _, writeErr := fmt.Fprintf(cmd.OutOrStdout(), "#%d %s\n", r.Issue, strings.TrimSpace(r.Phase+" "+detail)); writeErr != nil {
			return writeErr
		}
	}
	if err != nil {
		if resume.Reauthorize {
			return registrationFailure("Change recovery refused. Refresh status and verify the legacy run, exit proof, clean branch, registered Coder, triggers and one matching open change.")
		}
		if resume.Coding && resume.Branch == "" && resume.Version > 0 && errors.Is(err, store.ErrStale) {
			return registrationFailure("Coding retry is stale or unsafe. Refresh 'batonic status --once --issue N' and keep the recorded SHA. Check target ancestry, bot access, worktree, linked changes and confirmed exit.")
		}
		return registrationFailure("Polling failed. Check the registration, keychain, network and task state.")
	}
	if failed {
		return registrationFailure("Task blocked. Inspect the issue, workspace and remote project before further writes.")
	}
	return nil
}

func taskDetail(r daemon.Result, gitLab bool) string {
	var parts []string
	if r.InterruptedRun > 0 {
		parts = append(parts, fmt.Sprintf("run=%d", r.InterruptedRun))
	}
	if r.PullRequest > 0 {
		label := "PR #"
		if gitLab {
			label = "MR !"
		}
		parts = append(parts, fmt.Sprintf("%s%d", label, r.PullRequest))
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
	if r.Phase == "Blocked" {
		parts = append(parts, "["+blockedPhase(r.Reason, gitLab).label+"]", nextStep(r.Reason, false, false, gitLab))
	}
	return strings.Join(parts, " ")
}

func preparePoll(ctx context.Context, db *store.Store, home, root string) (daemon.Target, error) {
	lab, err := db.FindGitLab(ctx, root)
	var p store.Project
	var checkout checkout
	tool := "gh"
	switch {
	case err == nil:
		tool = "glab"
		checkout, err = inspectRemote(ctx, root, lab.RepositoryPath, "GitLab")
		if err != nil || checkout.path != root || checkout.repository != lab.Repository || workspace.CheckRemoteProxies(ctx, root) != nil {
			return daemon.Target{}, registrationFailure("Check the registered GitLab origin, both remotes and local transport settings.")
		}
		p.ID, p.AuthorName, p.AuthorEmail = lab.ID, lab.AuthorName, lab.AuthorEmail
	case errors.Is(err, store.ErrNotFound):
		checkout, err = inspectCheckout(ctx, root)
		if err != nil {
			return daemon.Target{}, err
		}
		p, err = db.Find(ctx, root)
		if err != nil || checkout.path != root || !strings.EqualFold(p.Repository, checkout.repository) {
			return daemon.Target{}, registrationFailure("Check the registered project and Git remote before polling.")
		}
	default:
		return daemon.Target{}, registrationFailure("Check the saved GitLab registration.")
	}
	if checkout.name != p.AuthorName || checkout.email != p.AuthorEmail {
		return daemon.Target{}, registrationFailure("Check the registered author identity before polling.")
	}
	cfg, err := config.Load(home, p.ID)
	if err != nil {
		return daemon.Target{}, registrationFailure("Check global and project configuration before polling.")
	}
	if _, err := exec.LookPath(cfg.Agents[cfg.Coding.Agent].Command); err != nil {
		return daemon.Target{}, registrationFailure("Install the configured coding agent or check config.yaml.")
	}
	if _, err := exec.LookPath(tool); err != nil {
		return daemon.Target{}, registrationFailure("Install " + tool + " and add it to PATH.")
	}

	return daemon.Target{GitHub: p, GitLab: lab, Settings: cfg}, nil
}
