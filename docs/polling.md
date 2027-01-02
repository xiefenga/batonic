# Poll GitHub and GitLab projects

[Registration](registration.md) · [Roadmap](roadmap.md) · [简体中文](zh/polling.md)

New projects default to `personal` with a host-specific CLI login. Both personal and `single-bot` (Coder only) use independent local review. Existing projects retain `dual-bot` with two platform identities and native review. All modes stop on host, repository or numeric actor mismatch. See [registration](registration.md) and the [local review trust boundary](architecture.md#local-review-evidence-and-trust-boundary).

Use only a trusted, registered checkout. This command can run local tools with your agent's permissions, push a branch, open a PR or MR, publish a review and push repairs. A worktree provides no operating system sandbox. Check target protections and human-only merge restrictions separately. Back up an existing database before upgrading. Migration preserves registrations and tasks. Schema version 14 adds a digest of the coding issue identity and content. Version 15 records initial fetch failures. Version 16 adds durable platform read retries and preserves schedules from retry previews of versions 14 and 15. Version 17 tracks revision evidence. Version 18 adds private task messages. Version 19 adds online retries. Version 20 records provider deadlines. Version 21 records review input digests. Version 22 records target syncs. Version 23 records review submissions. Version 24 adds CI details. Version 25 adds optional Merger registrations and merge intents after the retry and provider deadline migrations. Version 26 stores waiting merge requests and their authorization. Version 27 records task consent and withdrawal attempts. Version 28 stores process ownership, activity and daemon starts. Migration cannot reconstruct missing exit evidence. Version 29 stores task-specific repair offers, grants and their usage. Version 30 stores identity modes and local review receipts. Older builds cannot open the upgraded database. Read-only status can still inspect versions 11 through 29 without upgrading them.

```sh
batonic project poll ./checkout --issue 42
```

Omit `--issue 42` to check tracked PRs or MRs and scan open issues once. Registration alone never enables polling. The foreground process prints task states and skip reasons in discovery order, then exits. A blocked task returns a nonzero status.

## Native issue dependencies

In GitHub **Relationships**, mark CLI issue #42 as **blocked by** API issue #41. On GitLab, add an **is blocked by** issue link on #42. Keep the usual owner and authorized trigger labels on each issue you want Batonic to implement. No new configuration or issue syntax is required. Batonic reads [GitHub blockers](https://docs.github.com/en/rest/issues/issue-dependencies) and [GitLab issue links](https://docs.gitlab.com/api/issue_links/) with the registered Coder's polling credentials. It never edits links. Related issues, reverse links, parent relationships, mentions and checklists do not gate dispatch.

Run the poll above or enable daemon polling. Use `batonic status` or `batonic status --once --issue 42` to inspect the result. While #42 shows `Waiting` with `awaiting merge #41`, independent issue #43 can run. No agent, worktree or repair round is needed for waiting. Polling #42 never starts #41. After delivery or link removal, the next successful poll checks authorization, controls and the current target tip before starting #42. A queued task checks again before coding. Pending waits survive restarts. Pause suspends dispatch and cancellation is permanent. Adding a link does not interrupt an existing run.

The daemon checks dependencies for up to four issues per project in parallel. It queues each ready issue as its checks finish. If the default branch needed to verify a prerequisite remains unavailable after retries, the issue stays in `Waiting` for a later poll.

Before the first coding prompt, `--retry-coding` and `--resume-session` recheck dependencies. A dependency found before reservation leaves the saved startup state unchanged. If a dependency appears after a fetch retry is reserved, Batonic records that the run never started and preserves the retry budget and schedule. For a manual retry, use the latest command from status after resolving the dependency. A scheduled fetch retry also waits for dependencies and checks again on the next poll. The target may advance only by a verified fast-forward. Only `startup_fetch` can replace the initial coding baseline.

- For each reachable prerequisite, Batonic requires a single native closing PR or MR merged into #42's target in the same repository. Use a closing link the provider recognizes. Approval, passing CI and closing the issue or an unmerged change are insufficient. For `ambiguous changes` or `wrong target`, check closing links and the destination branch. If no closing link is available, including on some non-default branches, verify delivery manually before removing the blocker.
- For non-code work or an `external dependency`, confirm completion yourself and remove the blocking link. Batonic treats every link as requiring delivery and never follows it into another project. For `cycle #42 → #41 → #42`, correct a blocking link in the path and poll again.
- For `evidence unavailable`, check service availability, API version, tier and project visibility. Missing permissions, incomplete pages, fewer visible blockers than reported on any visited issue or more than 64 distinct issues including the candidate prevent admission. Simplify oversized graphs and retry. An unmet dependency stays in `Waiting` and is checked again. A successful read that confirms the same wait resets the retry budget. If the dependency clears, the queued run shares the remaining budget through dispatch. A failed dependency read uses bounded backoff only for temporary errors. Exhaustion persists as `Blocked` with `retry_exhausted` or `rate_limit`. For `permission` or `authentication`, check the registered bot’s access. Restarting does not reset these blocks. Batonic cannot detect links a provider silently hides without a count discrepancy. Verify visibility with the existing project identity before enabling polling. Do not substitute personal credentials.

## Foreground daemon

New and upgraded registrations start disabled. After verifying each trusted checkout, enable the ones you want to poll. Start the daemon with at least one enabled project.

```sh
batonic project enable ./checkout
batonic daemon
```

Batonic snapshots enabled roots and the global limit at startup. Each project checks its registration, Git identity, remotes and settings before each pass. The first pass starts immediately. Each project starts a new observation pass every `scheduler.poll_interval` (default `30s`, overridable per project). Only one pass runs per project. If a pass takes longer than the interval, the daemon skips missed ticks and waits one interval before polling again. Failures double the delay up to 16 times the interval. A successful pass resets it. Other projects continue independently.

Press Ctrl+C to cancel work and wait for workers to exit. On macOS and Linux you can also send SIGTERM. Stop polling before running `batonic project disable ./checkout`, enabling another project or using an explicit project poll or run recovery. The OS releases the account lock on exit. Changing `HOME`, `USERPROFILE`, temporary directories or `BATONIC_HOME` does not allow a second poller.

On macOS and Linux, Batonic locks `/tmp/batonic-<uid>.lock` using the effective user ID. Leave this file in place while polling. Windows uses a global named mutex keyed by the account SID across login sessions. Explicit polls work on disabled projects and leave the preference unchanged.

Use `batonic status` during polling. Diagnostics go to stderr. For `daemon.poll_failed`, check the reported project ID, settings, checkout, credentials and network. For `daemon.task_blocked`, inspect task status before retrying. For login startup, configure a [per-user service](services.md) to run the foreground daemon.

### After a crash or wake

Run a normal poll or start the foreground daemon. Each pass checks saved claims and runs even if the issue has disappeared from the trigger list. A claim with no run can start once after fresh authorization. For an interrupted run, Batonic checks the original role, session, managed paths and clean commits. It rechecks the target, linked PR or MR, review, CI and merge state independently. A push alone leaves the task blocked. A verified repair keeps its original round count.

Under the account lock, startup checks interrupted runs before project preparation or discovery. Each new agent records the writer instance, run, target and process group (macOS/Linux) or named kill-on-close job (Windows). Batonic checks the entire group or job without signalling any saved PID. A missing leader, timeout, lost IPC or conflict cannot certify exit. Unix supervision covers processes that remain in the managed group. Do not use agents that detach helpers.

A surviving group, reused group ID, failed probe or missing ownership record (including older runs) leaves `termination_unconfirmed`. Preserve the tree. Check the original manager, account and descendants independently. Stop verified survivors through their owner, then restart polling to repeat the probe. Never kill by saved PID, edit SQLite or launch another writer. If proof is unavailable, retain the quarantine and inspect the work and remote history manually. Other tasks may proceed.

After exit confirmation run an ordinary poll to reconcile publications. For an interrupted repair, stop polling and inspect `batonic status --once --issue 42`, the recorded Coder tree, index, unstaged and untracked files, merge state and remote effects. Only if all edits belong to this repair and no write is outstanding, use the exact confirmation shown for the current run, task version and source head. For example:

```sh
batonic project poll ./checkout --issue 42 --resume-repair 31.18@89abcdef0123456789abcdef0123456789abcdef
```

This reserves one `resume_repair` run in the original session and round. It rechecks registration, permissions, trigger, controls, settings, review, CI, both refs and the managed branch. It accepts a resolved merge staged against the pinned target and preserves other edits. Unmerged index entries, a lost session, changed refs or possible publication after write access block continuation. Inspect late effects with ordinary polling. The command cannot override quarantine.

GitHub requires a formal verdict from the registered Reviewer on the exact head. GitLab also requires a saved receipt for that Reviewer, MR, run and head to verify approval. A retained approval alone cannot advance the task. If a write remains uncertain, poll again to check for late evidence. Recovery never repeats a prompt or creates another PR or MR.

### M7 offline recovery checks

Run `go test ./internal/daemon -run '^TestProcessRecovery$' -count=1`. Each stage opens the scenario’s temporary SQLite database in a fresh test process and exits without deferred cleanup. The test uses real managed Git worktrees, simulated ACP peers and exit certificates, GitHub facts from a test adapter and a loopback GitLab REST server.

| Interruption | Evidence checked after restart |
|---|---|
| Claim | Recheck authorization and start implementation once. |
| Coding | Retain uncommitted edits and block replacement without exit proof. |
| Push | Retain the branch and commit, stay blocked without a link and refuse writes after trigger revocation. |
| PR/MR creation | Recover the same link and head without restarting the Coder. |
| Review | Check a formal GitHub verdict or a saved GitLab receipt with current approval. |
| CI | Move from pending to failed, interrupt after recording the result and dispatch one repair on restart. |
| Repair | Restore the original Coder session and options, verify the new commit and retain one round. |
| Merge | Observe a human merge before persisting completion, then reach Done and retain the repair with cleanup set to `never`. |

The full offline suite also exercises role restrictions on startup retries, permission denial, pause, resume, cancellation and redacted log rotation and expiry. These checks do not establish live platform writes, pusher identity, agent service behavior or OS service restart. Live acceptance in #23 and #72 and per-OS validation in M8 remain separate.

### When a GitHub target branch advances

Batonic keeps the original coding baseline and worktree. For an open PR, GitHub must report it as mergeable. If the same target branch advances, Batonic checks ancestry from the last verified tip, the recorded PR base, issue linkage, authorization, repository, Coder, branches and exact head. Each further advance must extend the last verified tip. Review and CI still apply to the current PR head. Target movement alone never spends a repair round, rebases, pushes or merges.

If any page of an open GitHub PR reports `UNKNOWN` mergeability, Batonic discards the partial results and retries from the first page with bounded backoff. If a tracking poll exhausts its retries, the next poll can continue from the saved phase without repeating a review. Conflicts and missing evidence still block progress.

During a review or repair prompt, the managed Git and GitHub CLI helpers recheck the active task, authorization, linked PR, head and target before releasing credentials, including for read commands that use the same token. After a repair push, replies require a verified head matching the clean local descendant. These checks cannot prevent changes between credential release and GitHub processing the request.

For a task such as #113, stop the foreground daemon and substitute the registered checkout path. Run the following command once to restore observation and again to start the first review after fresh checks.

```sh
batonic project poll ./checkout --issue 113
```

Recovery applies only to a GitHub task blocked with `uncertain` before its first review, with a verified implementation, confirmed Coder exit, matching session, clean workspace, proven target advance and no outstanding write or verdict. The recovery pass returns `Reviewing` without launching an agent. If the task stays blocked, inspect the evidence before intervening. This command does not clear other blocks or replay the Coder.

### Live daemon controls

From another terminal under the same OS account, inspect the running daemon. Run the last command only when ready to stop polling across **all enabled projects**.

```sh
batonic daemon status
batonic daemon projects
batonic daemon tasks
batonic daemon stop
```

Status reports the startup count. Projects lists registrations by ID with platform and enabled state. Tasks shows recorded phases and flags by descending task ID. The daemon returns at most 256 rows per list and flags omissions. A live reply confirms daemon availability. Individual agent processes may have exited. With no verified reply the command fails. Use `batonic status --once [--all] [--issue N]` for a local database snapshot even when the daemon is stopped.

The endpoint follows the OS account across home overrides. Changing `BATONIC_HOME` changes the snapshot source but cannot select a different daemon. Stop acknowledges a shutdown request. Wait for the foreground process to join workers and exit before enabling or disabling a project. Start `batonic daemon` again to apply changes. If the reply times out, check the foreground process before trying again.

### Reload settings

After editing `config.yaml`, `projects/<id>/config.yaml` or global templates, run `batonic daemon reload` from the same OS account and Batonic home. The daemon validates global settings, permitted overrides for every enabled project and both renderings of each relevant prompt. Rejection keeps the previous limits and logging policy. Correct the files and reload again. Invalid or unaccepted policy changes can prevent dispatch even while status remains available. An unconfirmed reply leaves the outcome unknown. Check foreground diagnostics before retrying.

A successful reload wakes each project after its current pass. If dispatch policy changes, the next pass rechecks queued and retrying observations. Failed loads back off from the newly accepted project interval. Lower limits let running jobs finish and hold new admissions until both limits allow them. Reload never adds projects, clears a block or retries a failed run. A manual project poll still reads current files with the daemon stopped.

At claim time Batonic saves a digest covering the registration, workspace root, both agent definitions and models, review session policy and platform prompt versions. The digest contains no prompt text or credentials. Keep secrets out of ACP options. Batonic checks current settings, role credentials and authorization before use. Incompatible choices block further execution. Restore the original settings before a permitted retry. A missing session cannot be replaced by reloading. Legacy claims with no run acquire settings at first dispatch. Older runs without a digest remain observable but cannot launch another agent or clean up worktrees automatically.

### Control one task

Press Enter on a task in the dashboard or run `batonic status --once --issue 42` for a snapshot. Both show the applicable control commands. You can also run these commands in a separate terminal.

Run any of these examples from the registered checkout or a subdirectory. From elsewhere, pass `--project PATH`. These commands resolve the project from the checkout.

```sh
batonic task show 42
batonic task open 42 --project /path/to/checkout
batonic task pause 42
batonic task resume 42
batonic task retry 42
batonic task cancel 42
```

`show` lists the current phase, reason, next action and available controls. `open` uses the registered repository and recorded PR/MR number, falling back to the issue. Permanent cancellation requires pressing `y` in a terminal or passing `--yes` explicitly.

Issue-number controls use the account lock for offline writes or verified same-user IPC for the same Batonic home. A changed snapshot, missing handler or timeout never triggers a second attempt. Check status after an unknown outcome. Only eligible startup failures can use `retry` offline, with the recorded run, version and revision. With the daemon running, `task retry 42` requests the same live recovery as an exact key. Use `--live` to require the daemon. Messaging requires the live daemon and an eligible active run.

For automation, exact keys keep their existing behavior, including cancellation without a prompt.

Check the repository and copy the current `Control key` (project ID, issue number, task ID and version). Refresh it before each operation. The numbers below are examples. With polling stopped, run the command directly. With the foreground daemon running, add `--live` from the same OS account and `BATONIC_HOME`. You can also copy the key from `batonic daemon tasks`.

```sh
batonic status --once --issue 42
batonic task pause 1.42.7.12
batonic task resume 1.42.7.13
batonic task cancel 1.42.7.14 --live
```

To retry one task while the daemon is running, use the same account and home. Copy the current key from status.

```sh
batonic status --once --issue 42
batonic task retry 1.42.7.15
```

Exact-key `retry` always uses live IPC. The optional `--live` flag has the same effect. The reply names the step, for example `retry-coding accepted` or `resume-session already queued`. Acceptance records a request. The daemon checks eligibility again under normal capacity before dispatch. Check status for the outcome. After a timeout, replay the same key. A stale key requires fresh status. During backoff, a refreshed key can advance one safe read without restoring spent attempts. Provider rate limits still apply.

Use `resume` to clear a pause first. Retry can repeat safe startup, restore a saved interrupted session, check a scheduled fetch or reopen verification of a verified revision. An interrupted publication requires the recorded clean branch, commit and original session. Unconfirmed exit, uncertain writes and a completed review without a verdict require separate investigation. For offline recovery, the explicit commands below remain available.

When an enabled task reaches `repair_limit`, poll again to verify the current review and CI failures. If a repair is still warranted and process exit is confirmed, use the displayed key with `batonic task grant-repair 1.42.7.15 --live` or press `g` in the dashboard. Omit `--live` when polling is stopped. Check the project, issue, PR/MR, head, repairs used and proposed round. Press `y` to authorize that round alone. Press `n` or Escape to decline.

If CI becomes pending and the offer disappears, you can still resume a paused task with `batonic task resume 42` or the dashboard. Resume allows polling to continue. The repair limit stays in place until you confirm a fresh offer.

The grant survives restart. After a lost reply check status and history before acting. Batonic rechecks the snapshot before dispatch. Changed findings, a new head, pause or cancellation invalidate unused authorization. A certified startup retry can use the same grant. Only reservation of the first repair prompt spends it. Resume, retry and messages cannot add rounds. Further repairs beyond the configured limit require fresh confirmation. A repair grant does not authorize a merge or change existing merge settings.

Pause and cancel persist across restarts and work even for disabled projects. Batonic removes queued work and requests shutdown of running work. The writer remains reserved until the process tree exits. Success acknowledges the recorded request. Recheck status, especially after a timeout. For `termination_unconfirmed`, inspect the original processes and worktrees manually. Cancellation is permanent and preserves branches and uncommitted edits. Completed and cancelled tasks reject further controls.

If you pause after Batonic reserves an initial coding run but before it starts the Coder, the dispatcher can close the unused reservation. After resuming, check `batonic status --issue 42` for the explicit `--retry-coding` command. This includes a pause during identity checks, before the fetch starts, or after a successful fetch while Batonic verifies the baseline and coding directories or hands off to ACP. A mismatched baseline still blocks coding. If the fetch process tree might still be running, the writer stays reserved. Zero turns alone cannot prove that no process started.

If the dispatcher confirms that an ordinary review or repair never launched and no remote write was attempted, it retires the unused reservation and keeps the task paused in `Reviewing`. After resume, the next poll checks the current revision, review and CI again. No repair round is spent until the Coder reserves a prompt.

If the process already started and you pause during ACP initialization or while opening a new or saved session, Batonic waits for the supervisor to confirm cleanup. After resume, use the startup retry shown by `batonic status --issue 42`. An unconfirmed shutdown keeps the writer reserved.

Batonic saves the startup stage and exit proof together so a crash before the run ends preserves the same retry. If a control interrupts saving a restored session, the retry must reopen the exact original session. The GitHub Reviewer can stop safely up to the ACP handoff. On GitLab, this also applies if review preparation stayed read-only. Once approval withdrawal may have started, inspect the remote result before recovery.

Resume requires an enabled project and network access to check registration, issue authorization and any existing target, base, head and session bindings. It only clears the pause. Polling still checks native evidence and verifies sessions and permissions before prompting. Safety blocks remain in effect. For interrupted runs inspect remote writes and local edits before using the specific recovery steps below.

Once coding starts, the coding baseline stays fixed. Before first publication, GitHub and GitLab require the same target at its last verified commit or a proven fast-forward from it. Linked GitHub PRs can continue to follow verified advances. GitLab MRs remain pinned to the target verified at publication.

### Send context to the current agent

From an enabled checkout or a subdirectory, or with `--project PATH`, use the same account and Batonic home as the running daemon. Check the role and revision first. For shell-history-sensitive context, use stdin from a private source. Never include credentials.

```sh
batonic status --once --issue 148
batonic task message 148 "Check the new host verification comment on PR #149."
batonic task message 148 --stdin < private-note.txt
batonic task message --status MESSAGE_ID
```

Use one nonblank UTF-8 message (up to 4096 bytes, no NUL) per continuation. The receipt identifies the project, issue, role, run, version and revision. Replace MESSAGE_ID with the returned ID. Only an active implementation Coder or Reviewer with a saved session and another turn available can receive it. For example, a review without a native verdict can use the next normal turn to check a comment. An ended review, repair or one-turn recovery cannot be extended.

`queued` means accepted for the next safe continuation in that same session. Pause holds delivery. Cancellation, run exit (including shutdown on pause), daemon restart or a changed revision invalidates pending context (`expired`). Check the new recipient before authorizing another message. `delivered` means ACP returned successfully. Only native evidence determines progress. During dispatch or after an ambiguous send the receipt reads `uncertain`. Check the agent session and platform activity before sending anything again. Batonic never retries that instruction.

Queued text is encrypted with a daemon-only in-memory key and removed on reservation or expiry. Text-free receipts remain in SQLite. Keep the home and database including journal, WAL and SHM private (Unix owner only, Windows current account owner with access limited to that account, SYSTEM and Administrators, and inheritable account access on the directory). Batonic excludes text from diagnostics, status and public updates. The agent receives quoted private context and may retain session history. Context grants no changes to prompts, permissions, identity, target, merge policy or repair limits.

### Daemon diagnostics

`batonic daemon` writes readable events to stderr and private JSON Lines files under `$BATONIC_HOME/logs/` (default `~/.batonic/logs/`). Stdout stays available for command results. Only the daemon writes log files. The global `config.yaml` settings apply to both outputs on startup and reload.

```yaml
logging:
  level: info
  retention: 7d
```

Choose `debug`, `info`, `warn` or `error`. INFO includes `daemon.started` and `daemon.stopped`. DEBUG adds `daemon.poll_started` with a numeric project ID. Even at DEBUG, events omit raw errors, paths, credentials, issue content, prompts and session details.

Each start creates a new `daemon-<UTC timestamp>-<random suffix>.jsonl` file. Batonic rotates before a record would exceed 20 MiB and keeps at most five backups. Files expire by creation time after the configured number of 24-hour days. Batonic checks retention at startup, on reload, on rotation and hourly while running.

If stderr reports `daemon.log_failed`, polling continues with stderr alone. Check free space and ownership of the logs directory. Use a private directory (0700 with files at 0600 on macOS and Linux, an account-only ACL on Windows). File logging stops if the logs directory or any ancestor is a link. Set `BATONIC_HOME` to the physical path of the same home directory and restart to retry file logging.

## Foreground concurrency limits

The daemon shares one scheduler across enabled projects. Initial coding, independent review, repairs and explicit resumes share execution slots within the process. The global `scheduler.max_concurrent_runs` defaults to 4. The `scheduler.max_concurrent_runs_per_project` setting defaults to 2 and allows a project override. The lower limit applies to a single project.

Issue discovery and PR or MR observations run independently of agent slots. Even at capacity, the daemon saves new eligible issues as `Pending` and updates merge, review and CI evidence for other tasks. It skips runs it owns through process cleanup. After a restart, the normal recovery checks apply. A tracked task in retry backoff does not delay other observations or issue discovery. Refreshing a queued review or repair preserves its place in the queue and its project’s turn in the rotation. Other ready work can start while the read is in progress. A free slot admits queued work immediately after fresh validation. The manual `batonic project poll` command still waits for its runs to finish.

A shared scheduler rotates among runnable projects and deduplicates work by project and issue number. Each pass launches at most one agent per issue. Waiting for CI or a human merge releases the slot until a later poll. During retry delays the task stays reserved and other work can use the slot. On readmission, Batonic rechecks the task and revision.

Cancellation removes queued work and holds active slots through agent shutdown. If Batonic cannot confirm that the process tree exited, it records `termination_unconfirmed` and disables resume for that run. The scheduler retains the task and slot for its lifetime. If no slot can become available, queued work returns an error. A later poll reports the saved block without reserving another slot. If a human merges the PR or MR, Batonic records the merge and keeps both worktrees because process exit remains unconfirmed.

Run these offline checks from the source root to exercise the scheduler and daemon loop across three mixed GitHub and GitLab projects.

```sh
go test -race ./internal/daemon -run '^Test(Scheduler|Foreground)' -count=1
```

## GitLab foreground polling

Run this offline example from the Batonic source root. It uses temporary repositories, a local HTTP server and synthetic tokens. It exercises `glab` when installed.

```sh
go test ./internal/daemon -run '^TestGitLabForeground$' -count=1 -v
```

Batonic selects GitLab from the registered checkout. Keep both remotes, author and project transport settings unchanged. Allow the launcher to reach its private loopback proxy. The proxy uses the registered origin for Git and `glab`, including the first fetch. A trusted wrapper can use `BATONIC_ROLE` (`Coder` or `Reviewer`), `BATONIC_BOT_ID` and `BATONIC_BOT_LOGIN`. Keep the supplied environment and configure persistent, separate agent session storage outside the temporary tool home.

Assign the issue only to the registered owner. Use `gitlab.trigger.labels` (default `batonic::implement`). Batonic checks assignment notes, label history and current project membership. Use the default target for the first sandbox run. The MR needs reciprocal closing links on every target. Repeat the poll command once per step and after human merge.

```sh
batonic project poll ./checkout --issue 42
batonic status --issue 42
```

For a sandbox without CI, add this to the registered project's `projects/<project-id>/config.yaml` under the Batonic home. Remove it to restore the default.

```yaml
ci:
  mode: disabled
```

`disabled` makes no pipeline requests. In `auto`, empty or skipped pipelines do not prove absence. Batonic needs repeated evidence that project builds are disabled, separated by the discovery interval below. Otherwise it waits for current branch and MR pipelines, checking the source parent for merged results. Use `required` to insist on success.

The [GitLab prompts](../internal/prompt/templates/gitlab.md) use numeric project and MR identifiers. Global overrides are `prompts/gitlab-coding.md`, `prompts/gitlab-review.md` and `prompts/gitlab-repair.md`. Use `.ProjectID` and the fields below. Only the Reviewer may explicitly approve through `glab api -X POST 'projects/{{.ProjectID}}/merge_requests/{{.PullRequest}}/approve?sha={{.HeadSHA}}'`. Batonic withdraws retained approvals before a fresh review, verifies active approval by numeric ID and rechecks it against the recorded run on later polls. An ACP message or turn ending cannot approve an MR.

Use `Blocking: ` for required fixes in resolvable inline discussions on this head and `Optional: ` for suggestions. Batonic also checks change requests where supported. Conflicting signals or a missing continuation page prevent approval. The Coder can open an MR only during implementation. During repair, the proxy permits replies only in discussions on the tracked MR. The Reviewer verifies prior fixes and resolves findings where permitted. See the [no-CI sandbox evidence and remaining checks](gitlab-validation.md) for push attribution, approval recovery and deployment limits.

## Check local progress

Open a second terminal in any directory with the same Batonic home.

```sh
batonic status
batonic status --once
batonic status --all
batonic status --issue 42
```

Use `batonic status --history --issue 42 --limit 10` for a redacted text snapshot. Omit `--issue` for all projects. Filtering precedes the limit of 1 to 100 runs (default 20), newest run ID first. Finished and cancelled tasks are included automatically. Output uses numeric identifiers, UTC times, counts, fixed labels and guidance. It omits titles, paths, sessions, agent names and raw content. Use `batonic status --once` for tasks without runs.

The latest row for each task shows its current local phase and cumulative repair rounds. `retry_*` identifies a startup retry or an explicit first prompt in a saved session. Read retries cost no rounds. A recorded `running` state cannot prove liveness. Verify uncertain writes remotely before intervening and never repeat them blindly. Inspect `batonic status --once --issue 42` privately for recovery options because it includes paths and session IDs. Role, version, revision and session checks still apply at execution.

The default view lists unfinished tasks across registered projects. The single snapshot and expanded details show the repository and issue, phase, PR or MR when present, recorded CI state, repair count and any blocking reason. The latest run shows its ID, role, agent, recorded status and UTC start time. Tasks without runs remain visible. A dash means no value is recorded.

Use `--all` to include completed and cancelled tasks. Use `--issue 42` to see every matching task, including finished work, across repositories. Check the repository before copying the workspace path or session ID. For a Codex thread, copy the exact ID beside `Coder session` or `Reviewer session`. Each role shows its latest saved ID even if a newer run has no ID yet.

With interactive stdin and stdout, the dashboard opens on Tasks and refreshes every two seconds. Use `1`, `2` and `3` for Tasks, saved project polling preferences and the latest 100 runs. `--issue` filters tasks and runs before the history limit. Move with arrows or `j` and `k`, press Enter for details and Esc to return. Press `/` to filter the current view, Enter to apply and Esc to clear. Use `a` to preview task auto-merge consent or withdrawal and `A` to toggle finished tasks, Space to freeze or resume display refresh, `?` for help and `q` to quit. Freezing the display leaves the daemon running.

The default `merge.mode` is `manual`. Press Enter or run `batonic status --once --issue 42` to see the linked PR or MR. Merge on the platform and wait for Batonic to observe the result.

To allow individual confirmations, set `merge: {mode: confirm}` in the Batonic home’s `config.yaml` or `projects/<project-id>/config.yaml`. The project setting wins. Reload the daemon after editing. Repository files cannot grant permission. This setting alone never triggers a merge.

Before enabling automatic merging, run `batonic status --once` and review existing tasks. A global setting affects every project that inherits it. For one project, set `merge: {mode: auto, method: squash}` in the Batonic home’s `projects/<project-id>/config.yaml`. The project overrides each field independently. The method defaults to `squash`. You can also select `merge` or `rebase`. Unsupported platform or target methods block submission. GitLab does not support `rebase` here. On daemon startup or reload, both existing and new tasks inherit the settings. Ready changes may enter the queue immediately. Repository content, prompts, labels and agents cannot authorize merging.

For one task, press `a` or run `batonic task auto-merge 42`. Check the project, task, change, target, method and current policy before confirming. In the terminal or dashboard, wait for the complete preview before pressing `y`. Buffered input cancels confirmation. A task opt-in applies even under `manual` or `confirm`. It covers future revisions of the same change with the same target and method. Each head needs fresh verification of current approval, required checks, protections, credentials and the absence of active writers. Refresh and select again if the request is ambiguous or the preview has expired.

Press `a` again or run `batonic task auto-merge 42 --off` to keep the task off even under inherited `auto`. Switching a project to manual stops inherited automation only. Pausing a task, disabling a project or withdrawing consent stops pending local automation and requests removal of matching native entries. Changing task consent preserves separately confirmed one-time requests. A completed merge cannot be undone. If status shows `withdrawal unconfirmed`, check the PR or MR on the platform immediately. The platform may still merge if credentials are unavailable, an entry was replaced or a response was lost. Restarting does not repeat an uncertain cancellation.

With a compatible live daemon and a [registered Merger](registration.md#optional-merger-registration), select the task and press `m` or run `batonic task merge 42` in an interactive terminal. The merge command requires a unique issue match across all projects, regardless of the current directory. If multiple projects match, select the task in the dashboard. Check the project, PR or MR URL, full source SHA, target branch, method (default `squash`), checks and queue choice. Use `j` and `k` to scroll in the dashboard. Press `y` to confirm once or Esc to cancel. Preview again if the selection, revision or target changes. Both controls cancel if a key is already buffered when the full preview becomes visible. Redirected input or output cannot confirm.

Ready means you can inspect a proposal. Waiting means the daemon saved your request for a future poll. Queued means the platform accepted a queue entry. Merging awaits a result. A refusal requires a fresh preview after addressing the reason. If a response is lost, check status and the platform before retrying. Only platform confirmation establishes completion. Issue closure is separate.

Select a task and press `?` for available actions. Press `o` to open the linked PR or MR in your browser, or the issue if no change is linked. With a fresh snapshot and a compatible daemon for the same Batonic home, press `p` to pause or resume, or `x` to cancel permanently. Review the project, task, role, revision, reason and effect. Scroll with `j` if needed, then press `y` to confirm or Esc to go back. Freezing disables task changes. Quitting leaves the daemon running.

For pause, resume and cancel, Queued means the dashboard is checking the request. Completed confirms the daemon recorded the control. Check status for process shutdown. A stale selection or refusal requires a fresh check. If the outcome is unknown, verify it before retrying. The dashboard never resends automatically. Live retry, messaging and extra repair rounds are unavailable. See task details for applicable foreground recovery commands.

Tasks and `--once` put decisions (`Needs input`, such as missing review evidence or an exhausted repair budget) and technical problems (`Needs attention`, such as permissions or unconfirmed process exit) first. Confirmed runs follow, then waiting, unverified and paused tasks, then merge candidates and any visible finished work. Counts reflect the filter. Selection follows the task across group changes. Details include recent events and recovery guidance. Text snapshots retain recorded phases and reason codes. Cancelled tasks stay visible under `Needs attention` until process exit is confirmed. If checks disappear, CI shows `Empty` until the workflow confirms absence or observes new checks.

`Queued` awaits dispatch. `Verifying` awaits current evidence and `Waiting CI` indicates pending checks. `Retrying` requires a confirmed prompt on an explicit retry run. The snapshot has no reliable retry schedule. `Ready` requires a recorded merge candidate with current-head approval and passed or confirmed absent CI. If disabled CI leaves no evidence, the display stays at `Verifying`. Recheck live gates before a human merges.

The top bar shows daemon connectivity over verified local IPC. `Offline` uses local records. `Stale` marks a failed database read or expired live sample. Space holds the snapshot and both clocks until a fresh read on resume. Only a confirmed Coder or Reviewer prompt animates. After a turn, the daemon shows a static `Verifying` while checking platform evidence. While waiting for the next prompt, the dashboard shows a static `Coding`, `Repairing` or `Reviewing`.

Each daemon sample covers up to 256 runs using opaque identifiers derived from the writer generation and run number. Samples expire after three seconds. A running record shows `? Unverified` without a fresh match, including standalone polls and checks that an older daemon does not report. The latest run clock uses its recorded start and end or the snapshot time. Only confirmed work advances locally between reads.

Press Enter to inspect the control key, blocking reason and any applicable retry or session recovery command. Paused and cancelled tasks stop animating. The daemon stops reporting a prompt on cancellation or authorization revocation, even during process cleanup. A frozen view retains its previous data. Resume refresh and check the task version before using a control command.

Normal polls save and refresh issue titles. Batonic removes terminal and bidirectional controls and keeps up to 1,024 bytes at a grapheme boundary. Press `/` to search titles. The header identifies a single host and repository. Across projects, `P` and the project ID distinguish identical issue numbers on different hosts or repositories. Missing titles fall back to the host and repository. Older tasks gain titles on the next observation that supplies one.

Review and CI show independent evidence for the current head. `Approved` and `Changes` mean the registered Reviewer approved or requested changes. `Pending` means a check found no effective verdict. A dash means unknown. GitLab still checks the current round’s approval proof, discussions and supported change requests. The summary shows the last three local records in chronological order, including run boundaries, PR/MR discovery, review, CI, repair and blocking. UTC timestamps indicate local recording time, which can be later than the platform event.

Select a task, press Enter for details or run `batonic status --once --issue 42` to see merge conflicts, requested changes and failed CI together for the current PR or MR. When findings exist, the summary prioritizes them and their next actions. Inspect the target branch, review feedback and failed checks. For CI infrastructure problems, check the service and runners. Recheck findings marked `Unverified`. A failed read cannot establish clearance or approval. A fresh observation can clear a finding while the original safety block remains in force.

While CI is pending, `5/7` means five successes among seven eligible units in the complete observation. GitHub counts the latest workflow runs per trigger, independent checks and commit status contexts, excluding jobs covered by workflows. GitLab counts matching pipelines once per ID. Skipped and neutral units are excluded. `Fail…` flags a failure while other results are pending. Unreliable totals or totals above 999 fall back to the aggregate state. Counts never affect CI decisions.

Set `BATONIC_REDUCED_MOTION=1` for static markers or `NO_COLOR=1` for plain text. The dashboard uses terminal background defaults unless `COLORFGBG` identifies a light or dark background.

Text snapshots and history request a local daemon sample and remain available offline. A matching writer and run can show a live prompt or recovery in progress. Unmatched running records are stale or unverified. The last confirmed UTC activity is the recorded start, agent launch, prompt reservation or repair credential check. It cannot establish ongoing work. Both modes read the existing database without creating or migrating it. Viewing snapshots requires no credentials and does not contact a remote, trigger polling or start agents. A confirmed resume can check remote authorization and allow polling to continue.

## Codex ACP

Both roles launch `codex-acp` directly by default. **Run only in a trusted environment.** For implementation and repair, `agent-full-access` lets the Coder use the network, commit and read or write outside the worktree without interactive approval. This includes other projects, your checkout and local credentials. No Git writable roots are needed. The Reviewer uses `permission-profile:batonic-review` with read-only files and network access for posting reviews. Read access can still expose sensitive data. Isolate untrusted code and restrict bot permissions.

With polling stopped, use your regular Codex login for coding. Sign in once separately for review and retain the session directory. In a POSIX shell run

```sh
review_home="${BATONIC_HOME:-$HOME/.batonic}/codex-review"
mkdir -p "$review_home"
CODEX_HOME="$review_home" codex login
```

Batonic creates the review profile only if `config.toml` is absent there. Built-in `read-only` disables networking. Leave this file unchanged. Conflicting settings, unsupported modes, changed options on restoration and extra permission requests block work. See the [isolated check](agent-validation.md#codex-acp).

To retire `codex-acp-role`, finish tasks bound to old sessions first. Set `agents.codex.command` to `codex-acp` in global `config.yaml`, remove wrapper arguments, `CODEX_HOME`, `CODEX_CONFIG`, `INITIAL_AGENT_MODE` and any shared `config_options.mode`, and select `codex` for both roles. Restart polling. Explicit custom launchers retain their behavior. Issues cannot select permissions.

## Give the Coder access to managed Git metadata

Foreground runs use the registered checkout for identity checks. Batonic fetches the selected branch using the registered Coder transport into `<workspace.root>/<project-id>/project.git` and checks the fetched commit against the observed SHA. Coding and detached review stay at `<workspace.root>/<project-id>/<issue>/coding` and `<workspace.root>/<project-id>/<issue>/review`. Cleanup retains the bare repository and its branches. A changed repository binding, unsafe store, dirty tree or old checkout-backed tree can block work. Inspect and preserve existing work before retrying. Batonic does not migrate these trees.

For custom launchers only, a Coder retaining `workspace-write` can use these two validated paths as separate writable roots for implementation and repair.

| Environment variable | Writable directory |
| --- | --- |
| `BATONIC_MANAGED_GIT_DIR` | The project's bare repository for objects and refs |
| `BATONIC_CODER_GIT_DIR` | The linked coding tree's administration directory under `project.git/worktrees/` for HEAD, index and lock files |

Custom launchers should verify that the second directory is a direct child of the first directory’s `worktrees` folder. Stop on missing or unexpected paths. The Reviewer receives neither variable.

All tasks in a project share objects, refs and worktree metadata. A Coder with write access to the bare repository can affect other tasks and review metadata. Use only trusted code and agents. These grants do not provide isolation between tasks or authorize network access.

## Restore a saved session before its first prompt

If you paused after Batonic saved a session but before it reserved the first prompt, resume the task with its current control key. Stop foreground polling, then check `batonic status --once --issue 42` for `First prompt`. Replace the example arguments after the checkout with that value.

```sh
batonic project poll ./checkout --issue 42 --resume-session 31.18@89abcdef0123456789abcdef0123456789abcdef
```

This command requires confirmed process-tree exit and rechecks the task version, authorization, revision and worktree. It restores only the saved role, agent, session ID and options. Repairs must still pass current review and CI policy and count only when a prompt is reserved. If Batonic crashes after recording exit but before ending the run, the next writable database open checks the run and writer and preserves pause or cancellation. Missing or mismatched proof keeps the writer reserved.

## Retry a startup failure before the first prompt

Leave the daemon running for automatic recovery. After a confirmed, transient initial Git transport failure, the daemon saves the attempt and due time and releases capacity. It retries on the first eligible poll at or after each deadline, including after restart. The defaults are three retries after 30, 60 and 120 seconds. Set `execution.max_retries` to zero to disable them. Delays start at `execution.retry_interval` and double up to 16 times that interval. Temporary provider read failures during retry checks use the same retry budget as Git fetches. Confirmed loss of access stops retries. Fetch retries spend no repair rounds. Authentication, permission, missing repository or ref, local Git setup and unknown failures require inspection. Status reports fixed categories without Git output.

For an explicit foreground retry, stop polling first. Fix the local startup problem, check that the old process tree has exited and inspect the remote project for outstanding writes. Keep the existing role permissions. Read the latest local record for the registered project.

```sh
batonic status --once --issue 42
```

Look for `startup_fetch` (baseline fetch), `startup_launch` (launch or initialization) or `startup_session` (opening the session). For review, the `startup_resume_launch` and `startup_resume_session` variants require the exact prior Reviewer session and options. Use only the matching command below. Replace the example arguments after the checkout with the entire `Startup retry` value from status. It binds the issue, role, run ID, task version and full SHA.

Batonic checks the fetch process group on macOS and Linux and the job object on Windows. An ordinary fetch failure allows a retry only after the group or job is empty. A timeout, cancellation, signal or unconfirmed cleanup records `termination_unconfirmed` and disables startup retry. Check for surviving Git processes and preserve the managed repository for inspection.

For initial coding, keep the full SHA from the failed run, even if the branch advanced. The local command is an unverified hint. If it is stale, refresh status and check the target, access and linked changes. Never substitute a new SHA. At an unchanged tip a clean, detached coding tree at that commit is allowed.

The target may advance only by a verified fast-forward. Only `startup_fetch` can replace the initial coding baseline. Batonic resolves the tip and checks GitHub comparison or GitLab merge-base evidence before reservation and dispatch. For an advanced GitHub target, Batonic also checks the issue’s closing links and timeline cross-references for PRs merged into that branch. A linked merge blocks recovery unless it was already in the original baseline. Recovery requires confirmed fetch exit or failure to start, unchanged authorization and settings, no prior coding session or prompt, no worktree and no published or uncertain work. Missing proof, including older records without exit evidence, blocks this recovery. The new run uses the verified tip. The original run keeps its baseline and end time. Pausing invalidates a scheduled retry. After resume, use the current explicit command.

```sh
batonic project poll ./checkout --issue 42 --retry-coding 17.3@0123456789abcdef0123456789abcdef01234567
```

For review, the SHA identifies the unchanged PR or MR head. The clean detached review tree must already be there, including after a repair. Keep the original session policy. A fresh review uses a new session. A retry never withdraws a GitLab approval.

```sh
batonic project poll ./checkout --issue 42 --retry-review 28.11@89abcdef0123456789abcdef0123456789abcdef
```

If a repair failed during ACP initialization (`startup_resume_launch`) or could not open the original Coder session (`startup_resume_session` or a legacy `session` record), use this separate command. It requires recorded process-tree exit, no session or prompt on the failed run and no ambiguous writes. Batonic checks the latest exact prior Coder session ID, agent, options, worktree, branch, base and head. It rechecks authorization, native review and CI. The current CI policy must permit repair before Batonic reserves a retry. For example, switching from `auto` to `required` prevents retry while checks are absent. GitHub uses formal reviews at the current head. GitLab uses MR review receipts and discussions. The new run records `retry_repair` and spends a repair round only when reserving a prompt. It cannot switch writers.

```sh
batonic project poll ./checkout --issue 42 --retry-repair 31.16@89abcdef0123456789abcdef0123456789abcdef
```

Batonic checks registration, issue triggers, target, revision and native evidence again. A retry reserves a new run once, preserves the failed record and starts a new process with the initial prompt for that revision. Poll normally afterward. Stop on stale arguments, an existing verdict for a review retry, uncertain writes, unconfirmed exit or missing required sessions. Runs with a saved session or reserved prompt cannot use startup retry. See the separate recovery commands below.

## Reconcile a missing review submission

A completed turn or a recommendation cannot establish a verdict. Batonic checks the registered Reviewer’s native evidence on the exact revision. A late verdict ends reconciliation without another submission. On GitLab, approval still requires a matching receipt and active bot approval. Blocking discussions and change requests remain independent signals.

When the managed helper rejects a submission before handing off a write, Batonic checks two complete snapshots for absence. It then asks the same verified Reviewer session to check prior submissions, identity, base and head and finish only the outstanding decision. Each revision allows at most two such retries, subject to `execution.max_retries` and the remaining `execution.max_turns`. Restarting does not reset the count. Review retries consume no repair rounds.

If GitHub released a write token or the GitLab proxy may have forwarded a submission, empty reads cannot prove failure. Batonic performs bounded read-only checks. For **Needs input** with `review_submission_uncertain`, inspect the exact-head verdict and poll again. Never repeat an uncertain write. For `review_submission_limit`, check the managed tools, bot identity and native evidence before intervening. Ordinary turns without a submission attempt follow the normal review policy.

## Continue a review without a verdict

On the same PR or MR head, the Reviewer gets an initial prompt and one continuation on unchanged evidence. After two completed turns without a native verdict, Batonic releases the slot and shows `review_missing` under Needs input. A smaller `execution.max_turns` wins. New evidence before a prompt starts a new pair within the original run limit (default 10). ACP text never counts as a verdict.

Batonic remembers fingerprints of nonempty GitHub PR conversation comments and GitLab MR discussion notes by the registered owner’s numeric ID. It hashes each comment ID and trimmed body. New comments and unseen edits count. Timestamps, ordering, deletions, repeated content on the same ID, system notes and discussions pinned to other heads do not. Ordinary polls check for a late exact-head verdict before any further work.

For a completed Reviewer run with `review.session: resume`, check the remote writes and post new evidence, such as host test results. Use the latest run ID from `batonic status --once --issue 42` and the full head SHA.

```sh
batonic project poll ./checkout --issue 42 --resume-review <run-id>@<full-head-sha>
```

For older runs without saved inputs, run this command **before** posting the new result. The first call records the current conversation and stays blocked. Post a distinct result and run the same command again.

Batonic requires recorded process exit, the saved Reviewer session, a clean review tree, valid authorization and the verified revision. It preserves the original run and allows one ordinary review prompt in a new run. A confirmed local submission failure uses the separate retry budget above, even when new evidence arrives. Replaying the command or the same evidence cannot start another turn. A late approval or change request returns the task to ordinary gate checks without a prompt. If an upgraded run has an unconfirmed review submission or a pending GitLab discussion write, even new evidence cannot start another prompt. Conflicting or uncertain writes require separate investigation.

## Recover an uncertain GitLab review

A successful approval or withdrawal can return an approvals object without an MR ID. Batonic checks the authenticated Reviewer’s action and numeric membership, then independently reads the approval list and verifies the same open MR and head. Aggregate approval alone cannot prove who approved a revision. Batonic never automatically retries an uncertain POST.

A confirmed non-blocking discussion on the current head leaves approval available. After a confirmed blocker, the Reviewer can post distinct findings in the same turn. Duplicate requests and approval are blocked. An unconfirmed discussion prevents another submission. After a possible approval write, including when the agent exits or the turn is interrupted, fresh recovery requires the registered Reviewer’s retained approval to be visible for withdrawal. If it is missing, keep polling the original run.

If a completed Reviewer run is blocked as `uncertain`, inspect `batonic status --issue 42`, confirm the Reviewer has stopped and check the MR for outstanding writes. With `review.session: fresh`, use the latest blocked Reviewer run ID and the unchanged full MR head SHA once.

```sh
batonic project poll ./checkout --issue 42 --resume-review <run-id>@<full-head-sha>
```

Batonic rechecks authorization, the clean review worktree, target and source commits, MR links, discussions and change requests. Conflicting evidence blocks recovery. A new run preserves the old record. Before opening an independent session, Batonic withdraws only the assigned Reviewer’s retained approval if present and confirms absence. Approval requires a new explicit SHA-guarded action. Poll normally to recheck review and CI.

## Resume an interrupted run

Use the latest interrupted run ID shown as `run=` and the full 40-character SHA. Both commands recheck authorization and reserve at most one prompt per interrupted run. Only the local operator can change permissions. Recheck the bot login against `BATONIC_BOT_LOGIN` before any write.

For an interrupted implementation, first confirm the original writer has exited and no remote write is outstanding. For a clean detached tree use `batonic project poll ./checkout --issue 42 --resume-coding <run-id>@<baseline-sha>` with the original baseline.

For a committed local branch, stop foreground polling and run `batonic status --once --issue 42`. Use the run number and the last component of the control key (task version). In the listed Coder workspace, check that `git status --porcelain` is empty and get the full commit and branch from `git rev-parse HEAD` and `git branch --show-current`. Substitute those values in this example.

```sh
batonic project poll ./checkout --issue 42 --resume-coding 31.18@89abcdef0123456789abcdef0123456789abcdef:fix/topic
```

Batonic requires recorded process exit and checks the original session, task, workspace, triggers and registered Coder. An exact late PR or MR resumes tracking at its published head. A remote branch alone, unresolved write or different writer prevents republication. Only confirmed branch absence permits one continuation of the original Coder without spending a repair round. Keep compatible commits intact. For conflicts, merge the verified target into the unpublished branch, resolve conflicts and retest. Never reset or force push.

Title, description, priority and unrelated label edits do not revoke permission. Batonic checks the current owner, labels, trigger actors and target again before coding. Independent review uses the latest issue requirements. A missing provider response denies the write until the evidence can be checked.

For an older `authorization` block with no saved PR or MR, verify the original issue and confirm that you authorize tracking its existing change. Stop polling and obtain the run, version, full SHA and branch as above. Use the following command only if the original writer has exited and the managed tree is clean.

```sh
batonic project poll ./checkout --issue 42 --reauthorize-change 31.18@89abcdef0123456789abcdef0123456789abcdef:fix/topic
```

This checks the original session, exit certificate, current permissions, target history and exactly one open Coder change twice before linking it. It never starts a writer or republishes. Resume ordinary polling for review. If proof is missing or conflicting, preserve the tree and check the platform before retrying. Confirmed revocations on new runs remain blocked even if access returns. Do not use `--resume-coding` for authorization blocks.

A changed target or rollback reports `base_changed`. Trigger loss reports `authorization`. Transient reads deny writes and can report `retry_exhausted` or `rate_limit`. After a possible write, `ambiguous` means the remote outcome needs verification.

After confirming the old Reviewer has stopped and checking remote writes, run `batonic project poll ./checkout --issue 42 --resume-review <run-id>@<full-head-sha>` once. To continue an interrupted conversation, set `review.session: resume`. This requires a saved session, unchanged base and head, valid triggers, a clean review tree and no registered verdict. The next ordinary poll checks both gates. Inspect other blocked runs separately.

For GitHub, use the Git and gh executables under `BATONIC_TOOLS` in global prompt overrides too. Login shells can reorder PATH. An invalid default `GH_TOKEN` prevents an unmanaged gh inheriting that value from using the keyring. Only the managed gh substitutes the App token. This does not isolate a process that replaces its environment or uses a separate connector.

## Eligibility and destination

The sole assignee must be the registered owner. The default trigger is `batonic::implement`. All configured labels must be present. On GitHub the current assignment and every required label need timeline evidence from actors with verified write, maintain or admin access. Unverifiable triggers are skipped. Batonic rechecks eligibility and the target revision before prompting.

The target defaults to the repository's default branch. To select an existing alternative, add one standalone line to the issue body.

```text
Target branch: release/1.5
```

Use a simple branch name with ASCII letters, digits, underscores, dots, slashes or hyphens. Duplicate or invalid directives block work. The Coder chooses a separate development branch. On GitHub, default targets require the repository's native closing relationship. Other targets require a matching issue reference in the PR body. Both paths check the repository, numeric Coder identity, branches and exact head commit.

## Authorization changes and retries

Batonic uses one task per project and issue number. Before pickup, a reopened issue or a reapplied label can qualify through the usual assignment, label history and actor checks. Batonic blocks new work if the registered owner is no longer the sole assignee, a required label disappears, authorization fails or the issue closes. Reopening or restoring a label does not clear that block or create a second writer. Changes between observations may be invisible. A completed task stays complete.

Keep the selected target, including an explicit non-default branch. GitHub reports conflicts through `mergeable`. GitLab uses `has_conflicts` or `conflict` in `detailed_merge_status`. Normal polling rechecks new conflicts and tasks blocked by `merge_conflict`. An unexpected head, unverified target advance, missing writer exit proof, changed ownership, lost session or dirty tree prevents automatic recovery. Inspect the reason with `batonic status --once --issue 42`. Preserve any local work.

During `Syncing`, Batonic fetches the verified target and asks the original Coder to merge that commit locally, address current review requests and failed checks together, run project checks and commit. Each source and target SHA pair gets at most one attempt. A conflict alone costs no repair round. Combined fixes cost one, and an exhausted limit blocks either case. If the target moves before the prompt, polling can refresh the pair. If it moves after local edits, inspect the saved work.

Only the Coder bot can publish the verified descendant to the existing feature branch. Branch synchronization never force pushes, writes to the target or merges the PR/MR. After an uncertain push, compare the remote head with the local commit and let polling reconcile it. Do not repeat the push. Review and CI restart on the new head.

For issue discovery, pending claims and tracked observations, temporary network failures, HTTP 408, 429, 500, 502, 503 and 504 can trigger up to `execution.max_retries` additional attempts. GitHub also signals limits with GraphQL `RATE_LIMITED` or a 403 with zero remaining requests or a retry header. The delay starts at `execution.retry_interval` and doubles up to 16 times that interval. Backoff holds no run slot and consumes no repair round. After exhaustion, inspect the scan error or blocked task. Permission denials and identity changes require intervention.

The default waits are 30, 60 and 120 seconds. Set `execution.max_retries` to zero to disable additional attempts. A later `Retry-After` date or delay, or a rate-limit reset timestamp, extends the wait. GitHub GraphQL rate limits include reset times even on HTTP 200 when provided. If CI and trigger reads both fail temporarily, the later deadline applies. All waits are capped at 24 hours. SQLite records the attempt, due time, read stage and a fixed reason code. Restarting waits only for the remaining time. While discovery backs off, the daemon continues to observe tracked tasks and wakes for earlier task deadlines. A failed discovery scan that spends its budget gets one probe per later poll until it succeeds.

Task retries check the saved version and head, registration and current authorization before dispatch. Pausing, cancelling or advancing the task invalidates its schedule. Pending checks and optional CI absence follow the normal CI policy. For `ci_timeout` inspect the current revision’s checks. For `ci_infrastructure`, `retry_exhausted` or `rate_limit` check runner availability, connectivity and provider quotas. Startup recovery remains explicit and requires safe startup evidence and confirmed cleanup. Verify uncertain writes on the platform before taking action.

GitHub baseline fetches use a read-only token. During a reserved prompt, GitHub write credential requests and GitLab proxy writes recheck the run, trigger and revision. A failed temporary read denies that request. A confirmed revocation blocks the run even if the trigger returns during the same prompt. After a repair push, the Coder can reply on the new head only if it matches the clean managed branch and descends from the previous head. Batonic cannot recall credentials already released or requests already sent.

A rejected GitHub polling token permits one renewal for the same verified App, role, installation and repository. GitLab project tokens cannot renew this way. Restore the credential for the registered bot and verify the binding before continuing. Neither provider falls back to a personal account.

Paused and cancelled tasks cannot dispatch or accept late work. A timeout does not authorize replay. Polling can reconcile a late PR, MR, review or repair only against the original run and exact revision. A matching merge can finish a blocked task without restarting an agent. A different merged head cannot complete it. Keep the worktrees and inspect the platform history and `batonic status` before intervening. Use only the explicit recovery command offered for that run. If the required session or exit proof is missing, stop for manual inspection. Batonic never silently substitutes a session.

## Prompts and results

The GitHub [embedded template](../internal/prompt/templates/coding.md) can be replaced by `prompts/coding.md` under the global Batonic home. The Go template receives `.Repository`, `.Issue`, `.Target` and `.Continuation`. Both renderings must be nonempty. Agent options and explicit environment values belong in the global configuration. Keep secrets out of templates. The managed Git and gh helpers use scoped App credentials.

A session is saved before the first prompt. Automatic implementation continuation is limited by `execution.max_turns` and requires a clean, unchanged detached baseline with no matching PR. Uncertain writes stop the writer. A subsequent poll can confirm a late PR for the recorded branch and SHA without starting another writer. Preserve blocked worktrees for inspection. `Reviewing` means the PR is being tracked for review and CI. Running `batonic project poll` manually never submits a merge. In `confirm` mode, the daemon processes your confirmed request during a later poll. When project policy or task consent permits automatic merging, the daemon queues eligible changes during polling. The daemon verifies the exact revision and platform requirements again before submission. A queue entry or timeout requires remote reconciliation before another submission.

## Review and repair

For manual polling, repeat the command for each step. Each pass starts at most one agent run per issue. The Reviewer uses a separate detached worktree. On GitHub it uses its own App. Only the registered Reviewer's effective formal review for the exact head counts. A dismissed review blocks progress. Open threads are reported separately. Batonic never resolves them automatically.

CI and review are observed concurrently. On GitHub the default `ci.mode: auto` requires two observations without signals or active workflows separated by at least 30 seconds or half the CI timeout, whichever is shorter. An external service could still start later. Choose `required` to require success or `disabled` to skip CI observation. Job and step names help distinguish failed tests and builds from runner failures. Unknown failures need human attention. A new revision resets CI and invalidates previous approval.

After both gates settle, the original Coder resumes by exact session ID and handles both causes in one repair. The default `repair.max_rounds` is three. Re-reviews resume the Reviewer unless `review.session` is `fresh`. Missing sessions, revoked authorization, unexpected heads, base changes and uncertain writes block work. `AwaitingMerge` means both applicable gates passed on the last observation. Continue polling to detect changes.

Global GitHub templates `prompts/review.md` and `prompts/repair.md` can override the embedded templates. In addition to the coding fields, use `.PullRequest`, `.Branch`, `.HeadSHA`, `.Round` and `.CIFailed`. The agents read findings and job logs directly with scoped credentials.

## After a human merge

Poll again even if the issue is closed. Batonic tracks the PR or MR independently, records a confirmed merge as `Done` and reports the issue's actual state. A non-default target can leave the issue open. Closing the PR or MR without merging blocks the task. Batonic does not close issues.

With the default `workspace.cleanup: on_merge`, cleanup requires a merge attributed to a GitHub User or a GitLab merge user verified by numeric ID through the human user filter, an unchanged head and verified clean managed trees. This actor type cannot prove that branch protections enforce human-only merges. Dirty or unverifiable trees are retained. The developer checkout and local branches are preserved. Set `workspace.cleanup: never` to retain managed trees.

## Waiting for a merge

The daemon processes explicitly authorized requests during polling. Reaching `AwaitingMerge` alone never requests a merge. After #166 merges into main, the next poll refreshes all tracked changes before #177 can proceed. If #181 conflicts, syncing its branch invalidates the previous confirmation. Pausing, cancelling, revoking authorization or changing the target prevents a waiting request from dispatching. If a submitted request loses its receipt, check the original change on the platform before considering another submission.

Withdrawing a waiting request prevents submission. If the provider already received the request, check its native queue and merge status. A missing queue entry alone cannot confirm removal.
