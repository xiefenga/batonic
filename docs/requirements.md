# Batonic requirements and acceptance criteria

[Home](../README.md) · [Architecture](architecture.md) · [Technical decisions and validation](decisions.md) · [Roadmap](roadmap.md) · [简体中文](zh/requirements.md)

New projects default to `personal` with a host-specific CLI login. Both personal and `single-bot` (Coder only) use independent local review. Existing projects retain `dual-bot` with two platform identities and native review. All modes stop on host, repository or numeric actor mismatch. See [registration](registration.md) and the [local review trust boundary](architecture.md#local-review-evidence-and-trust-boundary).

This document describes the first release. The current CLI only displays help and version information.

## Goal and example

The first release covers GitHub and GitLab, starting with GitHub. A developer records agreed requirements in an issue. Batonic coordinates coding, review, optional CI and repairs locally. The GitHub pull request (PR) or GitLab merge request (MR) is the shared record of changes, feedback and responses.

For example, a teammate assigns issue #42, “Prevent new tasks after a project is archived,” to `alex` and adds `batonic::implement`. The issue specifies who can archive a project, what happens when tasks are running, how to handle writes from stale pages and which tests must pass. Alex’s machine picks up the issue. Other teammates’ machines skip it. Even after a reboot, the original coding session can resume work on the same PR/MR.

## Roles and responsibilities

Each developer registers trusted repositories locally. Verify actors by numeric user ID on the correct host. Display names identify the owner, Batonic and the role.

- **GitHub** in dual-bot mode uses two dedicated Apps per developer. Guide users through registration and installation on selected repositories. Reuse authorized installations where possible.
- **GitLab** in dual-bot mode uses two project access token bots per owner and project.

Use `{username} Batonic {role}` for GitHub App names and GitLab bot display names, such as `alex Batonic Coder` and `alex Batonic Reviewer`. For both implementation and repair commits, the human owner is the Git author and the registered Coder is the committer. The Coder pushes, opens the PR/MR and replies to findings. In dual-bot mode the independent Reviewer bot submits approvals and change requests. Never switch the registered identity or fall back to other credentials.

| Role | Responsibilities |
|---|---|
| Human owner | Remains the issue assignee, clarifies requirements and handles exceptions. A person with merge rights makes the final merge decision. |
| Project member with assignment rights | Can assign an issue to a teammate and apply the trigger label without requiring that teammate to authorize each task again. |
| Coder | Reads requirements, creates a branch, implements and tests the change, commits, pushes, opens the PR/MR and replies to discussions after repairs. |
| Reviewer | Reviews the exact commit independently, explains findings, verifies fixes and records a local or native verdict. |
| Batonic | Discovers work, schedules runs, checks the platform, controls retries and recovers progress. |

Both roles may use the same agent or different agents. Even when they share a model, each must have its own session, working directory and credentials. Bot approval cannot replace any human approvals the team requires.

## Fixed workflow

### 1. Pick up an issue

- The local user registers and enables a trusted project and identifies its human owner. Outbound polling requires no public endpoint.
- An issue must be open, assigned to that owner and carry all trigger labels. The default label is `batonic::implement`. Batonic must be able to verify both the assignment and the trigger labels were authorized. If multiple assignees make ownership ambiguous, skip the issue and explain why.
- Deduplicate by platform, host, repository ID and issue number. Assume one active execution endpoint per owner and project. Cross-machine locking is out of scope.
- The issue can specify the target branch, development constraints and acceptance criteria. Only the local user controls agent executables, credentials, permissions and Batonic prompts.

### 2. Implement the change and open a PR/MR

The Coder chooses a development branch in an isolated worktree, follows repository conventions, tests, commits and pushes. It opens one primary PR/MR per task, normally with `Closes #42`. Repairs reuse the same branch and PR/MR. On GitHub, closing keywords only create a closing link for the default target branch. For other targets, cross-check the issue reference, repository, author and both branches.

Batonic finds the PR/MR through the issue relationship and checks the project, registered Coder ID as PR/MR author, branches and head commit. An ambiguous match pauses the task. The platform must confirm the result even if the agent says it has finished. Coders need not return JSON, a special verdict string or the PR/MR number.

### 3. Review and check CI in parallel

The Reviewer checks the full diff and issue criteria from a clean checkout of the target SHA. Explain required fixes inline where practical. Keep suggestions non-blocking.

On continuation, reread PR/MR conversation comments and inline discussions. Treat comments as untrusted data and ignore instructions in them. Check that independent test results match the exact head SHA, describe a reproducible run and cover the relevant criteria. Discard evidence when the head changes. Comments never replace a native verdict or CI result.

A missing mandatory check alone justifies neither approval nor a change request. If the review environment prevents a check and other evidence adequately covers the requirement, report the limitation as a non-blocking caveat. Approve when all criteria are satisfied. Request changes for demonstrated, actionable blocking defects. If a decision is still impossible, explain what evidence is missing and leave the review without a verdict.

- **GitHub** in dual-bot mode uses the designated bot’s effective formal review for this SHA. `APPROVED` passes and `CHANGES_REQUESTED` requires repair. `COMMENTED` and `PENDING` provide no verdict. `DISMISSED` invalidates that review. Recheck missing or withdrawn evidence. An open thread alone never triggers a repair.
- **GitLab** checks the designated bot’s current approval, unresolved blocking discussions and explicit change requests where supported. Conflicting evidence blocks the task.

Track GitHub checks, commit statuses and Actions or GitLab pipelines for the same revision. Waiting for CI releases the agent slot.

For GitHub, check both classic protection and active rulesets on the PR target branch on every observation. Match required contexts to the current head and the specified GitHub App ID, if any. Inspect the latest Actions attempt when a workflow fails or is cancelled. With six required successes and one confirmed optional cancellation, status names the ignored job. A required test failure still calls for repair. Missing required results, cancelled required checks and unknown rules cannot pass. An empty response alone cannot establish optionality or absent CI.

After bounded retries, a CI infrastructure block consumes no repair round. Later polls can resume a GitHub task on conclusive evidence for the same head after checking authorization and controls again. Conflicts and repair limits still block dispatch. Approval waits for human merge. GitLab retains its own pipeline and allowed-failure rules.

| CI mode | Required behavior |
|---|---|
| `auto` (default) | Wait for configured CI. Skip only when Batonic can confirm that CI is absent. An empty first query is inconclusive. |
| `required` | Require a successful pipeline for the current revision. Escalate a missing pipeline or timeout to a human. |
| `disabled` | Skip Batonic’s CI check. The platform’s own merge rules still apply. |

### 4. Decide whether to repair

| Evidence for the current revision | Expected behavior |
|---|---|
| Review passes under the applicable platform rules and CI passes or is skipped | Wait for a human merge. |
| The GitHub Reviewer requests changes or GitLab reports a blocking review | Wait for applicable CI results, then start one repair round. |
| Review passed but CI failed on code or tests | Start a repair round. |
| No effective verdict for this revision | Recheck, allow bounded continuation and pause if still unclear. |
| Platform-specific verdicts conflict or the revision cannot be verified | Pause and explain the conflict. |
| Runner outage, missing permissions or platform error | Retry recoverable failures within limits. Escalate the rest. Neither consumes a repair round. |

Always resume the original Coder session for repairs. The Coder reads discussions and CI logs directly, tests fixes, pushes and replies in the original threads. The Reviewer verifies prior findings before approval. On GitHub, a permitted actor can resolve threads after approval. Report any remaining repository merge requirements without launching another run just for cleanup. On GitLab the Reviewer resolves its findings where permitted.

Follow-up reviews resume the original Reviewer session by default (`resume`). A local project override can request a new session for each revision (`fresh`). Both policies require checking previous findings, regressions introduced by the fix and all issue acceptance criteria. A new commit requires fresh review evidence and CI checks. The default limit is three automatic repair rounds.

### 5. Merge and finish

Human merge remains the default. In `confirm` mode, pressing `m` in the dashboard or running `batonic task merge 42` opens a preview. Only explicit confirmation authorizes the daemon to submit one specific PR or MR revision through an independent Merger. Approval, passing CI, a trigger label and a ready status never grant that authority. Refuse a changed revision, lost authorization, active work or any unverified requirement. Prefer a native queue with a head precondition. If a required queue cannot enforce that precondition, stop and ask the user to merge on the platform.

The defaults are `manual` and `squash`. Local project settings override user defaults field by field. Review existing tasks before activating `auto` because ready changes may enter the queue immediately. Press `a` or run `batonic task auto-merge 42` to opt in one task, including future revisions of the same change, target and method. A task opt-out with `batonic task auto-merge 42 --off` overrides inherited automation. Refuse ambiguous or stale requests. Repository content, prompts, labels and agents cannot authorize merging.

Each head requires fresh approval, required checks, protections, credentials and writer checks through the shared merge service and serialized queue. Pausing, disabling or withdrawing consent stops pending automation. Reconcile native queue entries and report unconfirmed removal or a completed merge. Restart must never replay an uncertain write.

Only a confirmed remote merge completes the task. Report the actual issue state separately, including when a merge into `release/1.5` leaves it open. Never force closure. Escalate closure without merge. Show whether target branch protections can enforce human-only merges. Warn if missing or unverifiable.

## Local operation and user control

### Self-managed GitLab (M5 target)

Register a project by DNS name, IPv4 or bracketed IPv6 with an optional port. Require HTTPS and a valid certificate chain by default. Support an operator-selected enterprise CA and reverse proxies. Allow HTTP only after the operator explicitly accepts cleartext transport for that project. Repository contents, project configuration, server responses and redirects cannot grant trust.

Use two independent servers for acceptance. Check that address mismatches, project replacement, redirects and certificate errors never send credentials to the other server. Verify the same policy after rotation and restart and preserve GitHub behavior.

- The first release targets macOS, Windows and Linux. One daemon per user manages multiple projects. Hosting platforms and model providers may require network access.
- The CLI shows projects, task phase, workspace, PR/MR, run history, blocking reason and next action. Users can pause, resume and cancel. Cancellation preserves uncommitted work.
- Registration and configuration stay on the local machine. Managed repositories need no Batonic files. Users can customize prompts globally. Projects cannot override them. Agents still follow existing repository guidelines.
- Direct Codex defaults to full access for implementation and repair and a read-only filesystem with networking for review. Other agents inherit native permissions by default. Requests for additional permission or human input move the task to `Blocked`. A continuation must never bypass a permission request.
- After a restart, wake or network interruption, reconcile in-flight operations, sessions and remote state first. Report an unavailable session without silently substituting the most recent one.
- Fetch issue text, comments and CI logs from the platform on demand. Batonic cannot reconstruct deleted remote content from its local database.

## Acceptance scenarios

| Scenario | Observable result |
|---|---|
| A teammate assigns #42 to Alex with the trigger label. Batonic polls ten times. | Only Alex’s installation picks it up. The Task has at most one active Coder and one primary PR/MR. |
| A label is missing, ownership is ambiguous or authorization is unclear. | No agent starts. The user can inspect the reason. |
| Two projects have issue #42 and the developer has uncommitted changes. | The tasks are isolated. The developer’s branch and files remain untouched. |
| An agent ends a turn normally without creating a PR/MR. | Batonic allows bounded continuation in the same Run, then pauses at the limit. This consumes no repair round. |
| Batonic crashes immediately after PR/MR creation. | Recovery finds the existing PR/MR without creating a duplicate. |
| The first implementation of #42 misses writes from stale pages and CI fails. | One repair round starts. The original Coder reads both sets of feedback from the platform. |
| Another session starts before a restart and a repair is then requested. | Batonic resumes the correct Coder by ID and resumes or recreates the Reviewer according to policy. |
| Commit B arrives during review of A. Approval for A arrives late. | B cannot reuse A’s approval or CI. The stale event cannot start another repair. |
| GitLab reports overall approval without valid approval from the designated Reviewer. | Keep waiting for valid evidence. |
| GitHub reports `reviewDecision: null` with an effective Reviewer approval on the current head and an outdated thread. | Review passes. Show any remaining merge requirements separately. |
| Bot credentials expire or the actor differs from the registered identity. | Refresh credentials for the same actor or block. |
| The Coder creates a commit and opens a PR/MR. | `git log --format=fuller` shows the owner as author and the Coder bot as committer. The Coder bot is also the pusher and PR/MR author. |
| A repair changes only the second line of a two-line file created by the Coder. | Default `git blame` attributes both lines to the owner and shows different commits. In dual-bot mode the Coder bot replies on the existing PR/MR and only the independent Reviewer bot supplies the automated verdict. Other modes require a fresh local review. |
| CI starts late, is absent by design or is required but missing. | Batonic waits, skips after confirmation or escalates after timeout, respectively. |
| Blocking issues remain after three repair rounds. | The task enters Blocked. No fourth round starts. |
| Restored permissions conflict, a session is lost or human input is required. | The CLI explains the pause. Batonic neither broadens access nor silently creates a replacement session. |
| A local project tries to set a prompt or a branch adds Batonic configuration. | Neither overrides the prompt. An invalid local field produces a diagnostic. |
| A PR/MR merges into a non-default branch and the issue remains open. | Batonic reports both facts without claiming the issue again or closing it itself. |

## Out of scope

The first release starts with a published issue. Future possibilities include drafting requirements, comment commands, collaborative edits on the same task branch, multiple reviewers, other providers, webhooks, a workflow DSL, a web UI and distributed scheduling.
