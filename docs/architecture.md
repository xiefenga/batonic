# Batonic architecture

[Home](../README.md) · [Requirements and acceptance criteria](requirements.md) · [Technical decisions and validation](decisions.md) · [Roadmap](roadmap.md) · [简体中文](zh/architecture.md)

This document describes the target architecture for the first release. The configuration fields, file layout and event names guide implementation. [GitHub registration](registration.md) loads local settings and saves verified bindings. The [foreground daemon](polling.md#foreground-daemon) polls enabled projects.

## Runtime model

A single Go binary provides the CLI and a local daemon. One daemon per user manages all registered projects, execution slots and child processes. Configuration applies per project. Scheduling operates on tasks. The first release implements one fixed issue workflow in Go. Settings adjust its behavior.

```mermaid
flowchart TB
    CLI[CLI] -->|Local IPC| Projects[Project and task control]
    subgraph Daemon[Batonic Daemon]
        Projects --> Events[Event dispatch]
        Projects -->|Enable project| Source[Platform adapter]
        Source -->|State changes| Events
        Events --> Workflow[Fixed workflow decisions]
        Workflow -->|State and pending actions| DB[(SQLite)]
        DB --> Scheduler[Scheduler]
        Scheduler --> Workspace[Workspace manager]
        Scheduler --> Runtime[ACP runtime]
        Scheduler -->|Verification requests| Source
        Runtime -->|Execution events| Events
        Workspace -->|Workspace events| Events
    end
    Source <-->|REST and GraphQL| GH[GitHub]
    Source <-->|REST| GL[GitLab]
    Runtime -->|stdio| C[Coder]
    Runtime -->|stdio| R[Reviewer]
    C <-->|Git and gh| GH
    C <-->|Git and glab| GL
    R <-->|gh| GH
    R <-->|glab| GL
```

| Component | Responsibilities |
|---|---|
| CLI and project management | Register, start and stop projects, load settings, check dependencies and identities, report progress and submit control requests |
| Platform adapters | Poll separately for new issues and ongoing work, translate native snapshots into events and verify results |
| Event dispatch and workflow | Process events serially for each task. Given state, observed facts and an event, return the next state, actions and reasons |
| Scheduler | Dispatch all runs, enforce global and project limits and handle timeouts, backoff, pauses and cancellation |
| Workspace manager | Prepare, reuse, inspect and clean up managed worktrees |
| ACP runtime | Start agents, negotiate capabilities, create or restore sessions and handle turns, permission requests and process exits |
| SQLite | Store associations, progress, execution records and the minimum technical state needed for recovery |

The foreground daemon serves status, project and task summaries, task controls and stop under the polling lock. On macOS and Linux both peers check kernel credentials against the effective UID. The socket lives in the private directory `/tmp/batonic-<uid>/`. Only an owned socket that refuses a connection is eligible for stale cleanup. Windows uses a local named pipe with an account SID ACL, remote clients disabled and peer process token checks in both directions. Neither transport accepts a path from a request. Each connection carries one request. Standard commands use a versioned line (160 bytes maximum) and an allowlisted JSON reply (64 KiB maximum). A separate task message frame allows up to 25 KiB including JSON escaping for at most 4096 UTF-8 bytes of context. Its reply contains only a refusal or a queue acknowledgement with the instruction ID. The server runs up to eight handlers with three-second deadlines. Clients also have a three-second budget. Stop cancels polling and joins handlers and project workers before releasing the lock. Each platform handles background service registration and process tree cleanup separately.

The [per-user startup examples](services.md) invoke the same foreground command directly. The manager handles login startup. The daemon retains account locking, IPC and graceful shutdown. The CLI never registers a service automatically.

## Platform boundary

Keep scheduling in `internal/daemon`. It owns polling, execution slots, persistence and dispatch. `internal/workflow` makes pure decisions. `internal/platform/github` and `internal/platform/gitlab` translate native evidence into the facts those decisions need. Use `PullRequest` (PR) internally for both platforms. Display GitLab merge requests as MRs. Preserve platform-specific rules for approvals and CI. The daemon queries APIs directly. Agents use Git and the appropriate CLI for collaboration.

## Domain model and data ownership

```text
Project (platform + host + repository ID + local repository)
└── Task #42 (one issue, one primary PR)
    ├── Run 1  Implementation  Coder A       Turn 1, Turn 2
    ├── Run 2  Initial review  Reviewer B    Reviews SHA 1
    ├── Run 3  Repair          Coder A       Produces SHA 2
    └── Run 4  Re-review       Reviewer B    Reviews SHA 2 (C if fresh)
```

| Entity | Persisted information |
|---|---|
| Project | Local ID, path, enabled flag, platform, host, repository ID, owner and role user IDs, installation bindings and credential references |
| Task | Project, issue number, registered Coder ID, primary PR repository and number, branch, workspace, phase, control flags, head SHA, session references for both roles, repair count, blocking reason and configuration version |
| Run | Task, role, purpose, agent, session ID, target SHA, start and end times, execution status, turn count, retry details, stop reason and minimal verification result |

- A **session** is a conversation managed by an agent. Batonic records the agent, runtime environment, working directory and exact session ID. A session can span runs and processes.
- A **turn** starts with ACP `session/prompt` and ends with its stop response. It may involve multiple model requests and tool calls. One run can span several turns.
- A **review** is a reviewer run. The task’s current SHA, run results and live platform state determine verification progress. The model has no separate entities for sessions, reviews, verification or discussions.
- **Data ownership** stays with the source. The platform stores issues, PRs, comments, approvals and CI logs. Git stores code and commits. Agents store conversations. Batonic reads IDs, statuses, versions and relationships on demand without copying the underlying content. It retains only redacted summaries of runtime diagnostics such as permission failures.

## Events and state transitions

Events such as `issue.ready`, `pr.head_changed`, `run.completed`, `ci.completed`, `pr.merged` and CLI control requests trigger decisions. Events describe observations. Actions describe work to perform. The decision function has no direct access to platform APIs, processes or the database.

```mermaid
stateDiagram-v2
    [*] --> Pending
    Pending --> Coding: Execution slot available
    Coding --> Reviewing: PR and new commit verified
    Reviewing --> Coding: Repair needed and within budget
    Reviewing --> AwaitingMerge: Current revision passes
    AwaitingMerge --> Reviewing: New revision confirmed
    AwaitingMerge --> Done: Merge confirmed
    Pending --> Blocked: Preconditions uncertain
    Coding --> Blocked: Human intervention needed
    Reviewing --> Blocked: Conflicting signals or limit reached
    AwaitingMerge --> Blocked: Unexpected change or closed without merge
    Blocked --> Pending: Recheck after manual resume
    Blocked --> Coding: Original coding work can resume
    Blocked --> Reviewing: Verification can resume
    Blocked --> AwaitingMerge: Checks passed
    Done --> [*]
```

The daemon's optional Merger consumes an explicit confirmation bound to a task version, repository, PR/MR, branches and head SHA. Status and submission use the same pure decision. Recheck the registration, live authorization, controls, writer activity, managed non-draft change, independent approval, required checks, discussions, conflicts and target rules immediately before submission. Exclude operations that can merge additional changes. Disabled workflow CI never waives platform requirements.

Confirmation pins the method (default `squash`) and queue choice in the durable intent. Verify both at preview and submission. GitHub direct merges specify the method and queued merges require a matching active queue rule. GitLab direct merges and trains specify the squash option and reject conflicting project settings. Unknown policy blocks submission.

Persist intent before dispatch and exclude new runs while the outcome is unknown or queued. After a restart, inspect pending and queued intents by registered project and original target, including paused or cancelled tasks. Even if a direct request timed out or an enqueue receipt was lost, read the original PR or MR and verify the repository, Coder, branches and head SHA. An open change, a missing queue entry or an inconclusive read cannot justify replay. Require definitive rejection and a new confirmation before retrying. Queue admission leaves the task in `AwaitingMerge`. Only remote confirmation for the tracked head advances it to `Done`. Record issue state separately.

The diagram shows the usual paths. Recovery determines the phase from current facts. A merged PR rules out further repairs even if the local phase still says Coding or Reviewing. Pause and cancellation are independent controls that take precedence over automatic execution. Waiting for remote results or a merge and entering a blocked state all release execution slots.

### Claiming work, isolating changes and finding the PR

1. Poll enabled projects for open issues. Verify the owner, all trigger labels and the actors who assigned the issue and applied the labels. On GitHub, cross-check timeline events against repository permissions. Skip ambiguous or unverifiable assignments. Deduplicate by platform, host, repository ID and issue number. Track existing PRs separately.
2. Batonic fetches a trusted baseline and creates a detached worktree in a separate directory. The coder reads the issue and project conventions, selects an allowed target branch, creates a development branch, commits and pushes. Batonic leaves the user’s checkout alone and never commits, pushes, rebases or merges on the coder’s behalf.
3. The Coder opens the PR with `gh` or `glab`. Prefer native closing links such as `Closes #42`. On GitHub check `closingIssuesReferences`. For a non-default target, cross-check the issue reference and workspace branch because keywords alone create no link. On GitLab check `closed_by` and `closes_issues`, using `related_merge_requests` for discovery. Require a unique match on repository, registered Coder ID as PR/MR author and both branches.
4. If PR creation has an uncertain outcome, check the platform before trying again. Repairs reuse the original workspace and PR. Each review uses a clean workspace separate from the coder’s, checked out at the target SHA. Keep the reviewer’s working directory stable across session restores.
5. After merge, check the actual issue state. Clean up only managed workspaces with verified ownership and no unsaved changes. Preserve the workspace on cancellation, conflicts, cleanup failure or uncommitted changes.

### Combining review and CI results

A new head SHA invalidates previous results. Schedule the reviewer run and optional pipeline checks independently. Recompute the next step whenever either changes. Neither process needs to stay alive waiting for the other. The platform review rules below apply to dual-bot projects. Personal and single-bot projects use [local review receipts](#local-review-evidence-and-trust-boundary).

| Check | Evidence and decision |
|---|---|
| Revision | Bind each run to its target SHA. Recheck the PR, target branch and latest diff before and after approval. A late result for A cannot advance B |
| GitHub review | Submit a native review for `commit_id` via `gh api`. Match numeric Reviewer ID and current head. Use the latest effective formal verdict. `APPROVED` passes and `CHANGES_REQUESTED` requires repair. Comments and pending reviews supply no verdict. Recheck dismissals and ambiguous evidence. Never infer a verdict from `reviewDecision` or thread status |
| GitHub threads | The Reviewer verifies fixes before approving. A permitted actor can resolve threads afterwards. Report outstanding repository rules separately. Never start a run solely to resolve threads |
| GitLab approval | Route an explicit `glab api` approval with the exact SHA through the Reviewer proxy. Bind the receipt to the verified run and recheck the bot in `approvals.approved_by` on each poll. Aggregate `approved` is insufficient |
| GitLab stale approval | Check for retained approvals before each new review. When necessary, have the reviewer withdraw its own prior approval and verify removal. Block if the approval cannot be attributed to the current round |
| GitLab repair | Check the reviewer’s unresolved, resolvable threads and `requested_changes` where available. Suggestions alone do not trigger repairs. Pause if explicit approval conflicts with a blocking signal |
| CI | Track GitHub Checks, commit statuses and Actions or GitLab pipelines. Accept only results that correspond to the current change. For merged results pipelines, verify the associated source commit. Distinguish pending pipeline creation, skipped checks, code failures and infrastructure problems |
| Merge | Once checks pass, keep tracking the PR while a human decides whether to merge. After merge, record whether the issue closed. Batonic never closes it on its own |

Once applicable checks finish, dispatch at most one repair according to the [requirements decision table](requirements.md). The coder reads unresolved threads and failed jobs directly. Technical errors, duplicate events and history replay must never consume extra repair rounds.

## ACP execution lifecycle

1. For each run, start the locally configured ACP server over stdio with the managed working directory, the configured role identity and isolated `gh` or `glab` settings. Drain protocol output and diagnostics concurrently to prevent blocking.
2. Check protocol version and capabilities with `initialize`. For a new session, call `session/new` and persist the returned ID before sending the first prompt.
3. Restore the exact coder session for repairs. Start a separate reviewer session for the initial review. Re-reviews default to `resume` and can use `fresh`. Prefer `session/resume`. If unavailable or explicitly unsupported for that session type, use `session/load` and consume the replay. Block on missing sessions, identity mismatch or uncertain restoration. Never substitute the most recent session.
4. Verify effective session settings and permissions, then send `session/prompt`. Handle `session/update`, permissions, cancellation and errors. The `end_turn` response only ends the current turn. Batonic never infers the engineering outcome from the agent’s final text.
5. Verify the run outcome. Check for a matching PR after implementation, a new commit on the original branch after repair and local receipts or native signals for the current revision after review. Recheck pending asynchronous updates. If the goal remains unmet and continuation is appropriate, send a follow-up prompt within the same run and session. Stop on ambiguity, permission requests or limits.
6. Release the agent process after the run. On cancellation, send `session/cancel` and answer pending permission requests before terminating the managed process tree according to the timeout policy. Confirm that the previous writer exited before starting another.

| Limit | What counts | Example |
|---|---|---|
| `execution.max_turns` | Prompts in one run, including the first | The agent finished its analysis but has yet to create the PR |
| `execution.max_retries` | Retries after technical failures | Recheck after backoff when the API is temporarily unreachable |
| `repair.max_rounds` | Repair rounds actually started for the task | Review findings and a CI failure on the same revision count as one round |

## Configuration and filesystem

### Layout and precedence

The default home is `~/.batonic` on macOS and Linux and `%USERPROFILE%\.batonic` on Windows. Set `BATONIC_HOME` to use another root. All files below are local. Registered repositories need no Batonic files.

```text
<BATONIC_HOME>/
├── config.yaml                       Global user preferences
├── batonic.db                        Registrations, tasks, runs and recovery data
├── prompts/                          Optional global customizations
│   ├── coding.md
│   ├── review.md
│   └── repair.md
├── projects/<project-id>/config.yaml  Optional local project overrides
├── workspaces/<project-id>/<issue-iid>/
│   ├── coding/
│   └── review/
├── logs/
├── run/
└── cache/
```

Apply general settings in order from **built-in defaults → global YAML → permitted local project overrides**. Merge maps by field and replace lists as a whole. SQLite stores the registration path, owner and remote project binding. Projects that use the defaults need no YAML file. Batonic ignores repository-local Batonic configuration.

**Prompts have exactly two sources, built-in templates and user-wide overrides.** For each role, use the matching file in the global `prompts/` directory if present, otherwise use the Markdown embedded in the binary. All projects share this choice. Project settings cannot supply prompt text, template paths or alternate directories. Batonic never scans projects for prompt files. Continuation prompts follow the same rules. Agents can follow existing project conventions in `AGENTS.md`, `CONTRIBUTING.md` and similar files. Issue and repository content cannot change Batonic launch arguments, credentials or permissions.

The settings loader accepts the fields in the examples below. A missing project file inherits global values. The workspace defaults to `workspaces` and cleanup accepts `on_merge` or `never`. Both roles default to `codex-acp`. Each file must contain one YAML mapping. Project directories use positive numeric IDs. The loader tracks the source file of each setting. Foreground polling uses both concurrency limits. The daemon uses the project polling interval. The daemon applies global log level and retention settings at startup and on `batonic daemon reload`, and [rotates private logs](polling.md#daemon-diagnostics).

### Draft global configuration

The example shows configurable settings. Concurrency, durations, retry counts and turn limits are proposed starting values. Set models and ACP options only when the selected agent supports them.

```yaml
scheduler:
  max_concurrent_runs: 4
  max_concurrent_runs_per_project: 2
  poll_interval: 30s

workspace:
  root: workspaces
  cleanup: on_merge

agents:
  codex:
    command: codex-acp
  claude:
    command: claude-agent-acp

github:
  username: alex
  trigger:
    labels: ["batonic::implement"]

gitlab:
  instances:
    team:
      host: https://gitlab.example.com
      username: alex
  trigger:
    labels: ["batonic::implement"]

coding:
  agent: codex
review:
  agent: codex
  session: resume
repair:
  max_rounds: 3
ci:
  mode: auto
  timeout: 30m
merge:
  mode: manual
  method: squash
execution:
  timeout: 60m
  max_turns: 10
  max_retries: 3
  retry_interval: 30s
logging:
  level: info
  retention: 7d
```

Example local project overrides for re-review and CI

```yaml
review:
  agent: claude
  session: fresh
ci:
  mode: required
```

| Scope | Supported settings |
|---|---|
| Global only | Agent registration, `command`, `args`, `env`, `config_options`, platform instances and host aliases, global concurrency, workspace root, log level and retention, global prompt files |
| Global defaults with project overrides | Per-project concurrency, polling interval, cleanup policy, trigger labels, agents and optional models for both roles, re-review strategy, repair limit, CI mode and timeout, merge mode and method, execution limits and retry parameters |
| Project registration | Local path, instance, remote project, owner and bot bindings. Instance aliases identify repositories only. They cannot authorize new credential destinations |
| System credential store | GitHub App keys and GitLab tokens per project and role. SQLite stores references only |

A single merge confirmation uses two authenticated requests bound to the same Batonic home. The daemon keeps the exact operation in memory for up to two minutes. It consumes the ticket before dispatch, and a restart invalidates unused tickets. The client cannot supply the method or queue choice. The daemon rechecks trusted settings and live requirements before writing. Each daemon poll checks outstanding requests against the platform, including after restart. It uses the original receipt when available and never resubmits. A definitive rejection releases the reservation. Unknown outcomes keep it pending. Merge submission requires a running daemon.

Task consent and one-time confirmation use separate tickets. SQLite records the consent revision independently of credential generation. Existing and new tasks without an override inherit the local project settings, with global defaults for omitted fields. An explicit task opt-out blocks inherited automation. A task opt-in covers future revisions of the same change, target and method. Each head must pass fresh verification through the shared queue. Withdrawal is persisted before attempting native removal. An uncertain outcome retains the reservation for manual verification and prevents a repeat write after restart.

Validate unknown fields, scopes, ranges and agent references on load. Report the source of effective settings. Resolve relative workspace roots against the global home. Reloaded scheduling settings can take effect at the next dispatch. Existing tasks record choices affecting session continuity and the global prompt version to avoid switching engines mid-task. Recheck rotated credentials and tighter permissions before the next use. Stale snapshots cannot grant additional access.

## Identity, permissions and trust boundaries

### GitLab addresses and identity (M5 target)

- The operator selects a trusted origin (scheme, host and port) for REST and glab. Verify the Git fetch and push URLs independently. Both must agree and match that origin and the full project path. Reject user information, queries, fragments and ambiguous paths. Arbitrary cross-host token use is out of scope.
- Identify the project by trusted origin and numeric project ID. Bind the full path, owner, role and numeric bot IDs. Proxy mode permits a different origin only in the advertised clone URL. Validate its path and never contact it. Stop if project or actor identity changes.
- Persist nonsecret transport policy with the registration. Existing registrations keep strict defaults. Recheck bindings at launch, rotation and workspace reuse. Keep tokens in the system credential store. Prohibit automatic downgrade, cross-origin redirects and personal credential fallback.

- **GitHub setup.** Dual-bot uses two Apps and single-bot uses only the Coder App. For personal repositories, offer private Apps. Submit a Manifest per role with a short-lived loopback callback and random state. Verify state and owner before binding. Exchange the temporary code locally, store the key and guide the user to select specific repositories. Verify the installation and repository IDs. Reuse authorized installations. A private App can only be installed on its owning account. Organization repositories may require a different registration and administrator approval.
- **GitHub credentials.** Bind host, owner, role, App ID, bot user ID and installation to the project. Exchange an App JWT over HTTP Bearer for short-lived installation tokens limited to the repository and needed permissions. Keep tokens in memory. Use read-only access for polling. Renew credentials for long runs and stop issuing them on cancellation. Agents receive no App private keys. Isolate `GH_CONFIG_DIR`, `GH_TOKEN` and Git HTTPS credentials while preserving necessary proxy settings.
- **Bot names.** Use `{username} Batonic {role}` for GitHub App names and GitLab bot display names. Use the owner’s platform username and `Coder` or `Reviewer`. For GitHub name collisions or length limits, shorten the username as needed and add a short suffix while retaining brand and role.
- **Git attribution.** For initial changes and repairs, set `GIT_AUTHOR_NAME` and `GIT_AUTHOR_EMAIL` from the owner’s effective Git settings and `GIT_COMMITTER_NAME` and `GIT_COMMITTER_EMAIL` from the registered Coder’s Git identity. Scope these values to the managed Coder process and its children. Leave global and shared repository settings untouched.
- **Platform actions.** Authenticate Git pushes, PR/MR creation and replies as the registered Coder. Authenticate native reviews as the Reviewer bot. Never infer these actors from Git metadata or offer a personal-account switch. In [GitHub sandbox PR #4](decisions.md#private-sandbox-experiment), repository activity identified the pusher independently of the commit fields.
- **GitLab.** Use one project bot for single-bot or two for dual-bot. Verify user IDs after rotation. Isolate `glab` and Git credentials by role. On both platforms prevent fallback to unrelated logins or personal SSH keys.
- Agents manage model accounts. [Direct Codex](polling.md#codex-acp) defaults to `agent-full-access` for implementation and repair. Review uses a separate persistent Codex home and `permission-profile:batonic-review` for read-only files and networking. Other launchers inherit native permissions by default. Only global `agents.<name>.config_options` may select advertised overrides. Mode names vary by agent. Verify effective values after creation and restoration.
- Restored sessions may retain old permissions. Pause and notify the user on policy conflicts, unsupported options or unverifiable restrictions. Answer outstanding requests without automatically granting extra permissions and block the task. Pause when human input is required.
- Collaborators can trigger local code execution. Register only trusted projects. Worktrees, separate processes and bot identities provide no OS sandbox. Keep tokens out of prompts, remote URLs and logs. Disable unnecessary credential inheritance. Use platform branch protection to restrict direct pushes and merges. Warn when human-only merges cannot be enforced or verified.

## Crash recovery and consistency

The daemon records a managed Reviewer submission attempt before credential release or proxy forwarding. The possible-write marker survives a crash even if the caller never receives a response. SQLite charges a focused retry and its prompt together against the same task, change and head. An explicit fresh GitLab review can settle a previous possible approval only after verified withdrawal. See [submission recovery](polling.md#reconcile-a-missing-review-submission).

Persist task state changes, action IDs and pending work together in a short transaction. Keep remote calls and process execution outside transactions. Recheck the task version, current SHA and control flags before dispatch. Repeated input can trigger another check but must never repeat a confirmed action.

After restart or wake, load unfinished tasks, inspect surviving processes, workspaces and sessions, then refresh issues, PRs, discussions, approvals and CI. A timeout leaves the remote outcome uncertain. Check for existing PRs, commits or reviews before deciding to continue, wait or request human intervention. External writes cannot be committed atomically with SQLite. Pause if side effects remain uncertain.

A project and issue number identify one task across closures, reopenings and trigger changes. Losing the sole owner, a required authorized label or the selected target stops dispatch. An unexpected head or unverified target movement blocks writes. A confirmed conflict on a linked change can reserve one sync per verified source and target SHA pair. The scheduler uses the existing Coder slot and session. SQLite records the pair and run together. The first prompt charges a repair round only for combined fixes. The original coding baseline stays fixed. After the agent exits, the supervisor checks both ancestors and the current remote tips before a single Coder push. Preserve both trees on uncertainty. See [polling and recovery](polling.md).

Track review, CI and merge conflicts independently for each project, PR or MR, head and target. Display evidence is separate from the task version. Failed reads mark the affected signal unknown and preserve findings for verification. A confirmed clearance allows a recurrence to surface again. A new head discards previous findings. Polling and restart do not duplicate dispatch or interrupt permission requests. Once dispatch gates pass, the original Coder session receives review findings and failed checks in one round. Conflicts stop ordinary repairs and require separate sync admission. Infrastructure errors do not trigger code repairs.

### Waiting merge requests

A waiting request records the explicitly confirmed task version, identity, Merger credential generation, PR or MR, source and target revisions, method and queue choice. Readiness alone creates no request. Repeated observations of unchanged passing CI and merge readiness preserve a confirmation. A task version change or Merger credential rotation invalidates it. The daemon skips observations pending a retry. Reservation consumes the request and copies its authorization into the pending intent in one transaction. A one-time confirmation remains distinct from inherited or task-specific consent. The daemon checks the applicable policy again after reservation and refuses automatic requests when no consent checker is installed.

Before dispatch, the scheduler reserves the host, numeric repository ID and target branch. Unrelated targets can proceed without waiting for an agent slot. After restart, reconcile the original intent even if task controls or the head changed. Only a durably verified merge or rejection releases that target. A missing receipt or queue entry leaves the outcome uncertain.

Refresh tracked changes on the target, including after external advances. Check dependencies in issue order, prefer the native queue and never change the confirmed operation. Recheck readiness and the target tip before writing. Conflict recovery uses the original Coder session. A replacement head requires fresh review, CI and authorization.

Withdrawal compares the exact stored request and task version. It removes the waiting request and advances the task version in one transaction, invalidating any copy already loaded by the scheduler. If submission wins the race, recovery follows the original target even after a pause or retarget. Only provider evidence can settle that write.

## Local review evidence and trust boundary

Personal and single-bot registrations use an independent Reviewer session in a detached review tree. The daemon prepares the tree and supplies no Coder token, Git helper or platform login to that process. Trust the local OS account, daemon, database, configured ACP executable and model. Environment isolation does not sandbox a malicious same-user process or prevent it reading other files. Treat repository content and review findings as untrusted data.

Only an explicit result in the active Reviewer turn, bound to the requested run and full head SHA, can produce a local receipt. Ignore replay, thoughts and tool output. Reject missing, malformed or stale results. Turn completion alone proves nothing. Persist the decision with task and run identity in SQLite. Recheck the linked revision and use only matching evidence for CI and bounded repairs. A changed head requires new review. Local acceptance is never native approval or merge authority. Dual-bot review still requires native evidence.

The local protocol accepts a single line such as `PASS <run> <sha>` or `CHANGES <run> <sha> 1:tests,2:correctness`. Record up to 16 one-based diff hunk numbers with categories (correctness, security, regression, tests). Discard free-form text.

Review and repair use the same diff hunk numbering. Start from the coding baseline until the first verified target sync. After that, use the latest verified sync target and confirm it is an ancestor of the head. A pending sync leaves the prior review base intact. GitLab retries check the pinned MR revision and existing local receipt before starting a local Reviewer.

A personal GitHub token retains write access even for reads. During target sync, the managed credential helper can supply it only for the supervised fetch before the agent starts. The supervisor checks ancestry and remote tips before publishing through a separate transport.
