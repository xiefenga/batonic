# Technical decisions and validation

[Home](../README.md) · [Requirements and acceptance criteria](requirements.md) · [Architecture](architecture.md) · [Roadmap](roadmap.md) · [简体中文](zh/decisions.md)

New projects default to `personal` with a host-specific CLI login. Both personal and `single-bot` (Coder only) use independent local review. Existing projects retain `dual-bot` with two platform identities and native review. All modes stop on host, repository or numeric actor mismatch. See [registration](registration.md) and the [local review trust boundary](architecture.md#local-review-evidence-and-trust-boundary).

This document records the choices for the first release, their rationale and the limits of current evidence. The experiments below ran in separate environments. Their results do not imply that Batonic already implements these capabilities.

## 1. One local daemon for multiple projects

| Decision | Rationale and trade-offs |
|---|---|
| One Go binary for CLI and daemon | The main workloads are polling, process management, concurrency control and protocol communication. Users supply Git, glab, ACP servers and credentials separately |
| Modular monolith with in-process event dispatch | All projects belonging to one user share concurrency limits. The first release needs no message broker, separate control service or public webhook |
| SQLite | Persist project registrations, task progress, session references and execution records. Local recovery is straightforward. Cross-machine locking would require separate design |
| Outbound GitHub / GitLab polling | Works on developer machines and catches up after sleep or network outages. Costs include discovery latency and API traffic |
| macOS, Windows and Linux in the first release | Share core logic and verify background execution, IPC, credential storage, paths and process tree cleanup on each platform |

### M0 engineering decisions

These choices guide the [M0 work](roadmap.md). The CLI uses Cobra. Batonic is licensed under [Apache-2.0](../LICENSE).

| Area | Decision and rationale |
|---|---|
| Commands | Cobra provides nested commands and shared flags. Keep parsing and output in `internal/cli`. Use explicit Go structs for configuration so allowed overrides remain visible. Defer parser selection to M2 and omit Viper. |
| Diagnostics | Use standard `log/slog` with DEBUG, INFO (default), WARN and ERROR. Keep results on stdout and human-readable diagnostics on stderr. The daemon writes [private JSON Lines](polling.md#daemon-diagnostics) under the configured home’s `logs/` directory. The limits are 20 MiB per file, five backups and seven days by default. |
| Data boundaries | Log event names and identifiers such as project, task and run IDs. Exclude credentials, raw URLs with credentials, environments, prompts, agent responses, ACP payloads, subprocess output and issue, review or CI bodies, even at DEBUG. Keep task history in SQLite. |
| Licensing | [Apache-2.0](https://www.apache.org/licenses/LICENSE-2.0) supports commercial integration and includes an explicit patent grant. |
| Build and test | Use native Go commands and `testing`. Avoid extra task runners and test frameworks. Introduce GoReleaser in M8. |
| Maintenance | Use Dependabot for Go modules and GitHub Actions. Pin actions to full commit SHAs. |

The foreground CLI defaults to INFO. Callers can enable DEBUG when constructing the handler. Events are `cli.execute` (DEBUG), `cli.invalid_arguments` and `cli.output_failed` (ERROR). The foreground daemon reports `daemon.poll_failed` (ERROR), `daemon.task_blocked` and `daemon.gitlab_http` (WARN) with the project ID. Allowed fields are time, level, fixed event names, a fixed usage hint and unsigned integer IDs (`project_id`, `task_id`, `run_id`). The daemon also reports start and stop (INFO), poll start (DEBUG), startup failure (ERROR) and file logging failure (ERROR, stderr only). All commands omit raw arguments and error text. Only the daemon writes log files.

### M0 checks

Run GitHub Actions on pull requests, pushes to `main` and manual dispatch. Cancel superseded runs on the same PR. Set timeouts, grant only read access to repository contents and keep ordinary checks independent of live accounts, secrets and paid models. Keep real integration probes separate.

- Build, vet, test and smoke-test help and version on Linux, macOS and Windows. Use the latest patch of the minimum Go series in `go.mod` (currently 1.25) and also check stable Go on Linux. Let every platform finish after a matrix failure.
- On Linux, check `gofmt` and `goimports`, run golangci-lint v2, and run separate race and `govulncheck` checks. Start without a coverage threshold.
- Enable `errcheck`, `staticcheck`, `ineffassign`, `unused`, `bodyclose`, `contextcheck`, `errorlint`, `nilerr`, `noctx`, `durationcheck` and `nolintlint`. Run `go vet` on each OS and omit the duplicate `govet` pass in lint.

SQLite driver selection, system credential libraries and platform-specific service installation still need validation. A foreground daemon is sufficient for the first end-to-end run.

### Profiling offline daemon tests

On macOS or Linux, set `REAL_GIT` to the absolute path of the approved Git executable before adding the shim. Use the same machine, tool versions, CLI availability and parallelism for both revisions. The tests strip inherited Git variables, so the temporary shim sets Trace2 inside each invocation.

```sh
(
  set -eu
  dir=$(mktemp -d)
  dir=$(cd "$dir" && pwd -P)
  cat > "$dir/git" <<SH
#!/bin/sh
export GIT_TRACE2_EVENT="$dir/events.json"
exec "$REAL_GIT" "\$@"
SH
  chmod 700 "$dir/git"
  PATH="$dir:$PATH" go test -count=1 -json ./internal/daemon > "$dir/test.json"
  tail -1 "$dir/test.json"
  grep -c '"event":"start"' "$dir/events.json"
)
```

Compare the passing package’s `Elapsed` seconds and all Git starts, including child processes. Keep raw traces private and delete the temporary directory after recording totals. Use the PR’s native Windows job to check package and job times separately. Local results do not establish release readiness or live platform behavior.

## 2. A fixed workflow driven by external events

The first release supports one sequence of work. An issue leads to implementation, a PR or MR, review and optional CI, repairs in the original session when needed, and a human merge decision. Go defines the transitions. Configuration can adjust agents, re-review behavior and limits. It cannot add steps or select another workflow.

An issue can remain open throughout coding, CI, repairs and the wait for a human merge. Batonic tracks the phase on the task and advances it using external facts about the current revision. Table-driven tests cover duplicate, late, out-of-order and rediscovered events after recovery. This requires neither a permanent history of all events nor a workflow DSL.

### Lessons from Symphony

The [Symphony specification](https://github.com/openai/symphony/blob/be10a1b79df723d6d7612b5651c8522704dafb2e/SPEC.md#L46-L70) provides examples of ticket polling, pre-dispatch checks, bounded continuation turns, failure backoff and workspace management. Batonic also needs to restore specific sessions for different roles, verify approval and CI on the current PR or MR and suspend coding dispatch while waiting.

In the pinned revision studied, [AgentRunner](https://github.com/openai/symphony/blob/be10a1b79df723d6d7612b5651c8522704dafb2e/elixir/lib/symphony_elixir/agent_runner.ex) can reuse a thread within a run. The [protocol implementation](https://github.com/openai/symphony/blob/be10a1b79df723d6d7612b5651c8522704dafb2e/elixir/lib/symphony_elixir/codex/app_server.ex) starts a thread on each new dispatch. An earlier macOS arm64 experiment used mock GitLab and Codex endpoints for an initial dispatch, automatic redispatch and dispatch after restart. With a two-turn limit per dispatch, it observed three `thread/start` calls, six `turn/start` calls and zero `thread/resume` calls. This result applies only to that revision and test path. Batonic uses its own scheduler and explicitly persists the identities needed for restoration.

## 3. ACP v1 for coding agents

The first release uses [Agent Client Protocol](https://agentclientprotocol.com/protocol/v1/overview) over JSON-RPC stdio with [coder/acp-go-sdk](https://github.com/coder/acp-go-sdk) as the Go client. Users register local ACP server commands. Codex and Claude Code can connect through existing adapters. OpenCode can serve ACP directly.

Validate Codex first, followed by Claude Code, Pi and Antigravity. The historical probes below cover a wider set of integrations.

Native interfaces can expose specialized features earlier, such as structured output and detailed permission controls in Codex App Server. Batonic coordinates execution and verifies outcomes through the platform API. Using ACP avoids maintaining a native client for each agent. The trade-off is an adapter dependency for some agents and the need to verify capabilities and error semantics by version.

- For [session restoration](https://agentclientprotocol.com/protocol/v1/session-setup), prefer `session/resume` without history replay and support `session/load` as a fallback. The coder and the default reviewer must support at least one way to restore a specific session. A reviewer that always uses `fresh` can work without restoration.
- The [end of a turn](https://agentclientprotocol.com/protocol/v1/prompt-turn) only means the agent has stopped processing the current prompt. External facts determine whether to finish, wait, continue or block. No fixed output format is required.
- Agents expose their own [session configuration options](https://agentclientprotocol.com/protocol/v1/session-config-options). Batonic applies [role defaults for direct Codex](polling.md#codex-acp). Other launchers inherit effective settings by default and support explicit user-wide overrides. It never grants blanket approval for [permission requests](https://agentclientprotocol.com/protocol/v1/tool-calls).
- Re-reviews reuse the reviewer’s session by default to preserve context about earlier findings. Select `fresh` for an independent assessment. In both cases, the reviewer must check the current commit and must never inherit the coder’s conversation.

### Experiments and limitations

ACP v1 experiments on macOS arm64 used real agent processes and a local mock model. The first process created session A and exited. A second created an unrelated session B. A third restored A by ID. The next request to the mock model contained A’s question and answer and no marker from B. The table lists evidence for the versions tested. Cross-platform compatibility remains unverified.

| Integration | Version tested | Confirmed behavior |
|---|---|---|
| [Codex ACP](https://github.com/agentclientprotocol/codex-acp) | 2.18.0, Codex CLI 0.180.0 | Cross-process resume and load, invalid ID errors, cancellation during generation |
| [Claude Agent ACP](https://github.com/agentclientprotocol/claude-agent-acp) | 0.120.1, Agent SDK 0.3.355 | Same as Codex ACP |
| [OpenCode](https://opencode.ai/docs/acp/) | 1.19.6 | Same behavior, with a different error code for invalid IDs |
| [Pi ACP](https://github.com/svkozak/pi-acp) | 0.0.36, Pi 1.11.0 | Cross-process load. The released version did not advertise resume |
| [Antigravity](https://antigravity.google/docs/ide/extensions/acp/) | 1.6.4 | Handshake advertised load and resume |
| [Grok Build](https://docs.grok.com/build/cli/headless-scripting) | 1.0.121 | Handshake advertised load and resume with restrictions on certain session types |
| [Cursor CLI](https://zed.dev/acp/agent/cursor) | 2026.12.23 | Handshake advertised load only |

The Go SDK v0.20.0 root package tests passed. The cross-process probes used JSON-RPC directly. Further validation must cover the Go client, real models, long sessions after compaction, real tool operations and unexpected process exits.

Permission experiments used isolated temporary settings. New [Codex ACP](https://github.com/agentclientprotocol/codex-acp/blob/main/docs/permissions.md) and Claude Agent ACP sessions read native permission settings. After defaults changed, existing sessions retained `read-only` and `acceptEdits` respectively. New sessions used the updated settings. OpenCode’s `mode` can mean `build` or `plan`. The tests checked reported session options. OS-level isolation and unattended execution of every tool remain unverified.

## 4. GitHub identities and review evidence

### Decision

Ship GitHub first and bring GitLab to the same core workflow before the first release. The daemon reads GitHub REST and GraphQL directly. Agents use Git, `gh` and `gh api`. A [developer-owned App pair](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/authenticating-as-a-github-app-installation) gives each role a distinct actor without a hosted signing service. Never distribute a shared signing key with the binary. Two tokens acting for the same user cannot provide independent approval.

For dual-bot use separate Coder and Reviewer Apps named `{username} Batonic {role}`. Reuse authorized installations and verify each repository. A [private App](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/making-a-github-app-public-or-private) can only be installed on its owning account. Surface organization policy and administrator approval requirements during registration.

### GitHub App key storage

The credential package uses [go-keyring](https://github.com/zalando/go-keyring/tree/v0.2.9) with the current user's system credential store. Each entry uses service `Batonic` and account `github.com/<owner-id>/<app-id>/<role>`. Only this reference belongs in SQLite. An unavailable or locked store blocks key access. Batonic never falls back to plaintext files.

- On macOS, unlock the login Keychain and allow access through `/usr/bin/security`.
- On Windows, use Credential Manager in the same user session. The key must fit in a 2,560-byte generic credential.
- On Linux, run a Secret Service provider with an unlocked login collection on the user's D-Bus session.

Default tests use an in-memory substitute. To check the native store, set `BATONIC_TEST_KEYRING=1` in the test process environment and run `go test -count=1 -run '^TestNativeKeyring$' ./internal/credential`. This writes a synthetic multiline value to a fresh random account, reads it back and removes it. The native round trip passed on macOS arm64. Windows and Linux still need native checks.

### Private sandbox experiment

On 2026-12-27, standalone scripts used Git HTTPS, `gh` 2.108.0 and real GitHub APIs in one private personal repository. The sandbox had two private Apps, each installed on that repository alone. These results cover platform behavior. No Batonic daemon or autonomous coding agent ran. All three PRs remained open. The Apps retained their original lab names.

PR #2 used the owner as both Git author and committer. PR #3 used the Coder bot for both. **PR #4 validated the selected policy (Option C)** with the owner’s GitHub noreply address and the Coder bot’s own noreply address. The first two setups served as controls. Neither is a selectable mode.

| Test | Observation | Design consequence |
|---|---|---|
| [App Manifest](https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest) | A loopback redirect exchanged the code for App credentials. Sending only `hook_attributes.active: false` produced a missing URL error. Omitting `hook_attributes` worked | Omit the webhook section. Expect browser confirmation, possible reauthentication and a separate installation step. Guide users away from the default all-repositories selection |
| [Authentication](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app) | App JWT via `GH_TOKEN` returned 401. HTTP Bearer worked. Both installations issued one-hour tokens scoped to the sandbox. Revoked tokens returned 401 | Use HTTP for JWT exchange, installation tokens for `gh` and isolated `GIT_ASKPASS` for Git HTTPS. Preserve necessary proxy settings |
| Issue #1 | The App read the assignee, trigger label, timeline actors and repository permission. `Closes #1` on PR #3 produced a `closingIssuesReferences` link | Verify assignment and labeling separately. Check [target branch behavior](https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/linking-a-pull-request-to-an-issue) before relying on closing keywords |
| Personal PR #2 | The owner’s self-approval failed with 422. The Reviewer App approved `4977cf7`. That approval survived the push of `bc3def9`, which the bot then approved separately | Match the review commit to the current head every time |
| Dual-App PR #3 | Coder cloned, committed, pushed and opened the PR. Reviewer requested changes inline at `c2f492c`. Coder pushed `b4d36b1` and replied. Reviewer approved the new SHA | Submit [native reviews](https://docs.github.com/en/rest/pulls/reviews) with `commit_id`. Use formal verdicts to drive repair |
| [GraphQL evidence](https://docs.github.com/en/graphql/reference/pulls) | `reviewDecision` was null on both approved PRs. REST and GraphQL logins differed by the `[bot]` suffix. Numeric user IDs matched | Match REST user ID to GraphQL bot `databaseId`. Inspect effective reviews even when the aggregate is null |
| Thread resolution | The outdated thread stayed open after approval. The Reviewer saw `viewerCanResolve: false` and received `FORBIDDEN`. The Coder resolved it after approval | Keep Reviewer code access read-only. Show any unresolved repository requirements separately. A thread alone does not trigger a run |
| CI | All four Actions runs for PRs #2 and #3 succeeded. The Coder retrieved job logs with `gh run view --log` | The fixture checked event delivery and identity only. Test failure classification with real jobs |
| PR #4 · Git | `git log --format=fuller` showed the human author and bot committer on `66f9fec` and `82221f4`. The second commit changed only line 2 of `attribution.txt`. Default `git blame` showed the owner on both lines, with one commit per line | Preserve both identities through repairs |
| PR #4 · GitHub | The PR commits page showed the owner as “authored” and the Coder bot as “committed” with separate avatars. REST linked both accounts. GraphQL blame returned the same pair for each line | Check account mapping separately from the names in Git |
| PR #4 · Platform actions | Repository activity attributed branch creation at `66f9fec` and the push of `82221f4` to the Coder bot. The same bot opened the PR. CI passed | Verify the authenticated actor independently of the committer |

Both PR #4 commits were `unsigned`. This test established account attribution for the tested email pair only. GitHub’s Verified badge, signed-commit requirements, contribution graph credit and GitLab push rules remain untested.

### Permission boundaries

Both Apps had read access to metadata, issues, checks, commit statuses and Actions, plus write access to pull requests. The Coder had `Contents: write`. The Reviewer had `Contents: read` and Git rejected its push dry run with 403. Neither App needed administration or workflow editing permissions for these tests.

The [merge endpoint](https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request) also accepts Contents write access. GitHub returned 403 for [rulesets](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets) on this private repository’s plan. Human-only enforcement and whether App approvals count toward required reviews remain unverified. Test protected branches, organization installation, cross-repository reuse and renewal during a long-running agent session separately.

## 5. Native GitLab collaboration with minimal verification

### Self-managed transport policy (decided, staged delivery)

A proxy can expose an instance that advertises a container name or internal HTTP address. Require the advertised URL to match the trusted remote by default. An operator may explicitly accept an origin mismatch while retaining project path and numeric identity checks. This exception grants no cleartext access.

HTTP exposes tokens and code and cannot authenticate the server. Warn at registration and require explicit per-project consent, even for private IPs. Scope private CAs to the project's REST, Git and glab processes. Keep certificate lifetime and hostname or IP checks. Stop with guidance if a tool cannot enforce the policy. Test policy with fixtures and record live compatibility separately.

### Two bots per person per project

For dual-bot create two identities with [project access tokens](https://docs.gitlab.com/user/project/settings/project_access_tokens/). Use the display name format `{username} Batonic {role}` and distinguish roles by actual user ID. Two personal tokens for one account share an identity. Human merge is the default. An explicitly authorized daemon submission requires a separate Merger identity.

| Identity | Suggested initial role and scopes | Registration checks |
|---|---|---|
| Coder | Developer, `api`, `write_repository` | Read the project, push development branches, create MRs and reply to threads |
| Reviewer | Developer, `api`, `read_repository` | Read code, open inline discussions, resolve threads and submit formal approvals |

These roles worked in one CE 19.7 project without CI. GitLab.com restricts project tokens by subscription tier. Self-managed instances may impose additional policies. Registration must report missing capabilities and never silently fall back to a personal account. Verify bot identity after token rotation.

The [`api` scope](https://docs.gitlab.com/security/tokens/access_token_scopes/) grants broad API access. Omitting Git write scope alone cannot prevent the reviewer from writing code through the API. Combine [branch protection](https://docs.gitlab.com/user/project/repository/branches/protected/), isolated environments and native agent permissions. Neither bot may push directly to the target branch or merge into it.

For the opt-in exception, use a separate repository-scoped GitHub App with metadata and pull request read access for reconciliation and contents write for submission, or a GitLab Developer project bot with only the API scope. Verify independent numeric IDs and target protection. Reject direct push rights, administrator privileges and rule bypass. Only local registration and the daemon handle Merger credentials. Keep them out of agent environments, prompts, worktrees and logs. Never substitute a personal account, Coder or Reviewer. Require a matching SHA on [GitHub submissions](https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request-asynchronously) and [GitLab train requests](https://docs.gitlab.com/api/merge_trains/).

### Agents use glab and the daemon uses REST

Agents use [glab](https://docs.gitlab.com/cli/) to read requirements, create MRs, [post and reply to inline comments](https://docs.gitlab.com/cli/mr/note/create/), [inspect CI logs](https://docs.gitlab.com/cli/ci/trace/) and [approve a specific SHA](https://docs.gitlab.com/cli/mr/approve/). They can use `glab api` when higher-level commands fall short. The first release requires no universal MCP support or custom suite of comment and code management tools.

A local experiment ran two concurrent glab 1.141.0 processes against a mock GitLab API. Separate `GITLAB_HOST`, `GITLAB_TOKEN` and `GLAB_CONFIG_DIR` values yielded the expected identities. The [CE 19.7 run](gitlab-validation.md) confirmed push identity without CI. Check permissions and agent environments on each deployment. The daemon queries REST directly to avoid depending on CLI output wording.

| Purpose | Evidence and limitations |
|---|---|
| Task routing | Check instance, project, owner ID, assignment authorization and labels. The human remains the assignee |
| MR discovery | The issue’s [closed_by](https://docs.gitlab.com/api/issues/#list-all-merge-requests-that-close-an-issue-on-merge) and the MR’s [closes_issues](https://docs.gitlab.com/api/merge_requests/#list-issues-that-close-on-merge) express closing relationships. Plain references only help identify candidates |
| Repair signals | [Discussions](https://docs.gitlab.com/api/discussions/) capture specific findings. [Request Changes](https://docs.gitlab.com/user/project/merge_requests/reviews/#prevent-merge-when-you-request-changes) supplements them where version, permissions and license allow |
| Review approval | The [approvals API](https://docs.gitlab.com/api/merge_request_approvals/) can check the SHA at approval time. Aggregate approval may be true without any approvers, and previous approvals can persist. Verify the designated bot and current revision |
| Merge follow-up | [Automatic issue closure](https://docs.gitlab.com/user/project/issues/managing_issues/#closing-issues-automatically) depends on the default branch, settings and permissions. Check the final states of the MR and issue independently |

## 6. Workspaces and configuration

[Git worktrees](https://git-scm.com/docs/git-worktree) let Batonic check out the baseline and review commit in separate directories. Batonic handles preparation and cleanup. The agent follows project conventions for development branches and commits. Worktrees share some Git metadata and cannot safely isolate untrusted code.

SQLite stores project registrations. Global YAML holds user preferences. Local project YAML stores only permitted differences. **Prompts come exclusively from built-in templates and user-wide customizations** shared across the developer’s projects. Team conventions remain in the original repository. See the [architecture](architecture.md) for the file layout and settings.

## 7. Implementation and open questions

Follow the [M0–M8 roadmap](roadmap.md) for sequencing and acceptance. See [polling](polling.md) for reassignment and reopening rules.

[Service templates](services.md) and [unsigned snapshots](distribution.md) have offline lifecycle tests. The [M8 checklist](readiness.md) tracks native service and credential checks, authorization and CI timing on both hosts, and remaining release gates. Windows timing in the [roadmap](roadmap.md) measures one pair of jobs. Live GitLab CI stays on hold.
