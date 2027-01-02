package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func formatHistory(entries []store.HistoryEntry, samples ...ipc.Activity) string {
	if len(entries) == 0 {
		return "No matching local runs recorded.\n"
	}
	var sample ipc.Activity
	if len(samples) > 0 {
		sample = samples[0]
	}
	var out strings.Builder
	out.WriteString("Recorded runs, newest first. Only matching live samples confirm activity. Platform facts are unverified.\nStartup and read retries do not add repair rounds. Round counts are current task totals.\n")
	seen := make(map[int64]bool)
	for _, e := range entries {
		end := "unrecorded"
		if e.Ended != 0 {
			end = time.Unix(e.Ended, 0).UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(&out, "Run %d  task %d  project %d #%d  %s %s  %s  turns %d  start %s  end %s", e.ID, e.TaskID, e.ProjectID, e.Issue, e.Role, e.Purpose, runState(e.Status, e.Activity, e.Reason, sample), e.Turns, time.Unix(e.Started, 0).UTC().Format(time.RFC3339), end)
		if e.LocalReview != "" {
			fmt.Fprintf(&out, "  local review %s (no platform approval)", e.LocalReview)
		}
		if e.LastActivity > 0 {
			fmt.Fprintf(&out, "  last confirmed activity %s", time.Unix(e.LastActivity, 0).UTC().Format(time.RFC3339))
		}
		if e.Reason != "" {
			fmt.Fprintf(&out, "  reason %s", e.Reason)
		}
		out.WriteByte('\n')
		if seen[e.TaskID] {
			continue
		}
		seen[e.TaskID] = true
		fmt.Fprintf(&out, "  Current local task %s  repair rounds %d", e.Phase, e.Rounds)
		out.WriteString(grantSummary(e.GrantStatus))
		if e.PullRequest > 0 {
			label := "PR #"
			if e.GitLab {
				label = "MR !"
			}
			fmt.Fprintf(&out, "  %s%d", label, e.PullRequest)
		}
		if e.Cancelled {
			out.WriteString(" (cancelled)")
		} else if e.Paused {
			out.WriteString(" (paused)")
		}
		if e.Block != "" {
			fmt.Fprintf(&out, "  reason %s", e.Block)
		}
		out.WriteByte('\n')
		if e.Block != "" || e.Paused || e.Cancelled {
			fmt.Fprintf(&out, "  %s\n", nextStep(e.Block, e.Paused, e.Cancelled, e.GitLab))
		}
	}
	return out.String()
}

func nextStep(reason string, paused, cancelled, lab bool) string {
	switch {
	case reason == "termination_unconfirmed":
		return "Verify the original process tree has stopped. Preserve the workspace and do not start another writer."
	case cancelled:
		return "Cancellation is permanent. Preserve local work and inspect any remote changes."
	case strings.HasPrefix(reason, "cycle "):
		return "Remove an incorrect native blocking link in the cycle, then poll again."
	case strings.HasPrefix(reason, "evidence unavailable "):
		return "Check native dependency support, visibility and service availability, then poll again."
	case strings.HasPrefix(reason, "awaiting merge ") || strings.HasPrefix(reason, "wrong target ") || strings.HasPrefix(reason, "ambiguous changes ") || strings.HasPrefix(reason, "external dependency "):
		return "Verify one linked change merged into the selected target. Correct the closing links or remove the native blocker after manual verification."
	case reason == "review_submission_uncertain":
		return "Check the registered Reviewer’s exact-head verdict and poll again. Do not repeat an uncertain submission."
	case reason == "review_submission_limit":
		return "Submission retries exhausted. Check the managed tools, Reviewer identity and exact-head verdict before any further action."
	case reason == "uncertain" || reason == "ambiguous" || reason == "repair_unverified":
		return "Write outcome unknown. Compare the branch, linked change and exact head on the platform. Do not repeat the write."
	case reason == "authorization":
		return "Check the owner, trigger labels and registered personal or bot permissions. For legacy blocks with an existing open change only, inspect project poll --help for --reauthorize-change."
	case reason == "permission" || reason == "authentication":
		return "Check the owner, trigger labels and registered personal or bot permissions. Keep the original role and credentials isolated."
	case reason == "session" || reason == "interrupted":
		return "Check the exact role, saved session and worktree. Use only a confirmed recovery option from 'batonic status --once --issue N'. Never substitute a session."
	case store.StartupFailure(reason):
		return "Check agent setup and baseline access. Inspect 'batonic status --once --issue N' for a guarded startup retry before any prompt."
	case reason == "ci_timeout" || reason == "ci_infrastructure" || reason == "retry_exhausted" || reason == "rate_limit":
		return "Check service availability and current-head CI. Read retries do not consume repair rounds."
	case reason == "review_missing":
		if lab {
			return "For local review, check the exact-head Reviewer response. For dual-bot, check the MR revision, approval and blocking discussions. For an exited inconclusive Reviewer, post new owner evidence and use --resume-review RUN_ID@SHA."
		}
		return "For local review, check the exact-head Reviewer response. For dual-bot, check the formal verdict on the PR head. For an exited inconclusive Reviewer, post new owner evidence and use --resume-review RUN_ID@SHA."
	case strings.HasPrefix(reason, "review_"):
		if lab {
			return "Check the MR revision, Reviewer approval and blocking discussions."
		}
		return "Check the registered Reviewer's formal verdict on the exact PR head."
	case reason == "repair_limit" || reason == "turn_limit":
		return "Inspect outstanding findings and failed jobs manually. The execution limit was reached."
	case reason == "sync_unverified":
		return "Check the previous writer exit, Coder session and sync history. Do not repeat an attempted source and target pair."
	case reason == "workspace" || reason == "head_changed" || reason == "base_changed" || reason == "merge_conflict":
		return "Preserve local edits and compare the worktree, source and target revisions before recovery."
	case reason == "configuration":
		return "Check project settings and original agent bindings before recovery."
	case reason == "closed_unmerged" || reason == "issue_closed":
		return "Verify the issue and linked change state with the owner before further work."
	case reason == "" && paused:
		return "Check 'batonic status --once --issue N' for the current control key before resuming."
	default:
		return "Preserve the workspace and inspect local and remote state manually before recovery."
	}
}

func liveActivity(ctx context.Context) ipc.Activity {
	reply, err := controlEndpoint.Call(ctx, "status")
	if err != nil {
		return ipc.Activity{}
	}
	return reply.Activity
}

func runState(status, id, reason string, a ipc.Activity) string {
	switch {
	case id != "" && slices.Contains(a.Recovering, id):
		return "recovering"
	case reason == "termination_unconfirmed":
		return "termination_unconfirmed"
	case status != "running":
		return statusValue(status)
	case id != "" && slices.Contains(a.Active, id):
		return "live prompt"
	case id != "" && slices.Contains(a.Verifying, id):
		return "verifying"
	case id != "" && slices.Contains(a.Waiting, id):
		return "waiting"
	default:
		return "running (stale or unverified, check daemon status)"
	}
}
