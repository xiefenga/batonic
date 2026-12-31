# M8 release readiness

[简体中文](zh/readiness.md) · [Roadmap](roadmap.md) · [Acceptance criteria](requirements.md)

**Preview only.** The owner permits a separate operator to publish `v0.1.0-beta.1` after independent review, passing CI and merge of the documentation PR. The planned [release](https://github.com/xiefenga/batonic/releases) includes unsigned ZIPs for `darwin`, `linux` and `windows` on `amd64` and `arm64`, plus `checksums.txt`. The [local snapshot instructions](distribution.md) do not publish these artifacts.

**Stable release remains on hold.** M8, [#140](https://github.com/xiefenga/batonic/issues/140), [#23](https://github.com/xiefenga/batonic/issues/23) and [#72](https://github.com/xiefenga/batonic/issues/72) remain open. Live GitLab CI stays deferred. Do not enable pipelines or provision runners for this checklist.

## Reproduce offline

Use Go 1.25+, Git and cached modules on each target. Run from a trusted source tree with no personal credentials, opt-in test variables or integration tags. See [local checks](../README.md#local-checks) for lint, race and vulnerability tooling. The vulnerability database may require network access.

```sh
go test -count=1 ./...
go test -count=1 -v ./internal/daemon ./internal/cli -run 'Test(SameIssueAcrossProjects|OpenIssueAfterReleaseMerge|ServiceLifecycle)$'
go test -count=1 -v ./internal/platform/github -run '^TestApprovalWithNullDecision$'
```

## Scenario matrix

Rows follow the requirements in order. Shared tests cover common rules. Provider columns identify additional fixtures, including dispatcher tests with synthetic platform facts. A dash means no separate test cited. N/A excludes that host. Temporary SQLite stores, local repositories, mock APIs and scripted ACP peers cannot prove live authorization, model behavior or service startup. See [recovery checks](polling.md) for crash boundaries.

| # | Scenario | Shared | GitHub | GitLab | Remaining check |
|---|---|---|---|---|---|
| 1 | Ten polls, one writer and PR/MR | `TestConcurrentClaimsAndWriters` | `TestOfflineIssueToPullRequest` | `TestTriggerEvidence`, `TestGitLabForeground` | Repeat with competing owners and count MRs. |
| 2 | Missing label, ambiguous owner or authorization | `TestPickup` | `TestRejectInvalidEvidence` | `TestAssignmentOrder`, `TestLabelRemoval` | Check skip diagnostics and zero launches. |
| 3 | Dirty checkouts, same #42 | `TestIndependentWorktrees` | `TestSameIssueAcrossProjects` | — | Repeat with GitLab and mixed registrations. |
| 4 | Normal end without PR/MR | `TestCoding` (workflow) | `TestOfflineStopConditions` | — | Verify same run, turn limit and zero repairs on GitLab. |
| 5 | Crash after creation | — | `TestCrashDuringImplementation/creation` | `TestRecoverMergedMR`, `TestGitLabForeground/crash` | Kill at the creation boundary and check for duplicates. |
| 6 | Stale page finding plus failed CI | `TestEvaluation` | `TestOfflineCombinedRepair` | `TestGitLabForeground/auto` | Verify original Coder reads both sources and repairs once with real failures. |
| 7 | Session B intervenes before restart | `TestRestoreExactSession`, `TestIndependentReviews` | `TestResumeInterruptedReview` | `TestGitLabForeground/recover` | Check both Reviewer policies with each adapter. |
| 8 | Late A approval after B | `TestEvaluation` | `TestReviewVerdicts` | `TestPipelineRace` | Inject late review and CI together, count repairs. |
| 9 | Aggregate approval only | — | N/A | `TestVerdict`, `TestApprovalPostconditions` | Require the designated bot on this revision across editions. |
| 10 | Null decision and outdated thread | — | `TestApprovalWithNullDecision` | N/A | Check merge restrictions separately from the verdict. |
| 11 | Expiry or actor drift | `TestCredentialRotation` | `TestRejectedPollingToken`, `TestRejectCredentialMismatch` | `TestVerifyProject` | Span expiry and confirm same actor or safe stop. |
| 12 | Author, committer, pusher and PR/MR author | — | `TestManagedAttribution` | `TestGitLabProcesses` | Verify authenticated activity and linked accounts on host. |
| 13 | Second-line repair, reply and independent verdict | — | `TestOfflineCombinedRepair` | `TestGitLabForeground` | Check blame, thread and numeric actors together. |
| 14 | Late, absent or required CI | `TestCIObservationWindow`, `TestEvaluation` | `TestCIOutcomes` | `TestPipelineEvidence` | Measure wait, confirmed skip and required timeout. |
| 15 | Three failed repairs | `TestEvaluation/fourth repair` | — | — | Run through three rounds and restart blocked with no fourth writer. |
| 16 | Conflict, lost session or human input | `TestRefuseUnsafeRestoration`, `TestTurnBlocks`, `TestControlsPreserveBlocks` | — | — | Inspect CLI reason and unchanged permissions and session ID. |
| 17 | Local or branch prompt override | `TestInvalidSettings`, `TestRevisionPrompts` | — | — | Plant branch config and check rendered prompt and local error. |
| 18 | Non-default merge, issue open | — | `TestOpenIssueAfterReleaseMerge` | `TestGitLabForeground` (main) | Repeat on GitLab release branch, verify no reclaim or close. |

## Native and live evidence

Apply every applicable row above to every cell. Each cell still needs full acceptance. Historical runs cover only parts of a cell.

| Host | macOS | Windows | Linux |
|---|---|---|---|
| GitHub | Partial on arm64, rows 1, 6, 12–13 | Pending | Pending |
| GitLab | Full matrix pending | Full matrix pending | Full matrix pending |

GitHub [PR #4](decisions.md#private-sandbox-experiment) was standalone. Batonic verified [PR #5 attribution](github-validation.md), [ten polls](issue-validation.md) and [PR #11 review and repair](review-validation.md). Pi ran scripted commands and the failed CI observation was injected. [GitLab CE 19.7](gitlab-validation.md) verified bot rotation, attribution, repair and human merge without pipelines. Keep this deployment evidence separate from OS certification.

### Local checks on 2026-12-30

The host ran macOS 27.3 (26C62) arm64 with Go 1.27.5, Git 2.54.0, gh 2.108.0, glab 1.141.0 and GoReleaser 2.20.7. No live ACP agent ran in these checks. Results apply to `8c0997590a29` unless indicated.

| Scope | Observed result | Limit |
|---|---|---|
| Offline tests and archives | The default suite passed on `8c0997590a29` and `e26f3b399dcf`, including the tests cited in all 18 rows. All six archive checksums matched for each of those revisions and `3e5b5066aaa7`. | Windows binaries were not run locally. Checksums do not verify installation. |
| macOS GUI session | A temporary LaunchAgent ran `3e5b5066aaa7`, upgraded to `8c0997590a29`, restarted and rolled back. Paths with spaces, IPC reload, rejection of a second daemon and removal passed. Schema 13 state survived. | Login, sleep, wake and cross-user access remain open. |
| Keychain and migration | Shell and launchd probes replaced and deleted synthetic credentials for separate roles. A separate database copy migrated from schema 11 to 13, reopened and passed integrity, foreign key and retained data checks. | No locked Keychain, live token rotation or schema downgrade test. |
| Debian 12.15 containers | Unprivileged arm64 and emulated amd64 runs passed the same binary upgrade and rollback, denied another UID access to IPC, recovered after SIGKILL and retained state after removal. Process cleanup tests passed. | No native Linux login, systemd user service or Secret Service. |
| GitHub sandbox | Read-only checks confirmed linked identities, blame and both pushes on each of PRs #5 and #11. Reviewer push dry-run returned 403 on #5. The change request and approval on #11 matched their respective revisions. | The default branch was unprotected. Organization approval and protected branch restrictions remain open in [#23](https://github.com/xiefenga/batonic/issues/23). |

The actual token expiry check in #23 ran earlier on `a6d56fb`. No new GitLab run was made for [#72](https://github.com/xiefenga/batonic/issues/72). Live pipelines remain deferred.

### Windows and WSL 2 on 2026-12-30

The [Windows report](https://github.com/xiefenga/batonic/issues/140#issuecomment-8206745534) and [WSL 2 report](https://github.com/xiefenga/batonic/issues/140#issuecomment-8206986298) list full tool versions, skips and results for all 18 rows at `d04704c57ddf`. The cited tests passed offline with simulated providers and scripted agents. Neither run certified live GitHub or GitLab workflows.

Both hosts checked all six unsigned archives per revision for SHA-256, layout and build metadata. Each executed only its own amd64 binary. Both upgraded from `3e5b5066aaa7` to `8c0997590a29`, restored the first binary and installed `d04704c57ddf`. Help, version, daemon queries, reload and graceful stop passed. Synthetic state survived binary rollback and removal with schema 13 and clean integrity and foreign key checks. Both hosts enforced one daemon across four concurrent launches and passed process-tree cancellation tests. Neither tested denial with a second real account.

#### Windows 11 Pro 10.0.26300.10251 (amd64)

- Lint passed only in the LF checkout. The default CRLF checkout produced gofmt failures. Both cache-enabled race drivers were interrupted after test processes exited. Only the uncached `go test -race -count=1 ./...` completed successfully.
- The limited interactive logon task started each installed version. Named-pipe IPC accepted the current account and rejected substituted SIDs at both ends. Manual scheduled restart recovered after forced termination. Credential Manager kept synthetic roles separate across interactive and scheduled reads and replacements. Deletion passed. A locked vault remains untested.
- The system restarted unexpectedly during a sleep attempt. After reboot, interactive logon automatically started one instance and polling resumed with expected missing-checkout failures. Normal sleep/wake and separate sign-out/sign-in remain unverified. Cleanup confirmed removal of the task, process and binary, then cleared synthetic state, credentials and temporary files.

#### WSL 2.7.14.0 · Ubuntu 26.04.1 LTS (linux/amd64)

- On ext4 with systemd 259.5, the user service survived shell changes. The Unix socket and lock belonged to the user with mode `0600`. Explicit restart recovered after SIGTERM and after SIGKILL left a stale socket. A separate database copy migrated from schema 11 to 13.
- The default user bus lacked Secret Service and the credential test failed safely. On an isolated bus, GNOME Keyring 50.0 passed role rotation, service access and deletion. Locking produced a sanitized error. In-place unlock failed, but restarting the private keyring restored access.
- After a distro restart the user manager failed to start unattended (`Result=resources`). There was no user bus or daemon. Once the operator started the manager, the enabled unit started automatically. IPC worked and the pending task and action survived. Cleanup removed the unit, link, process, socket, binary, test data and private keyring. Linger stayed off.

Neither incident has an established cause or a confirmed link to Batonic. WSL 2 leaves desktop Linux login/logout, suspend/resume and automatic keyring unlock unverified.

## Operator guide

1. Follow [distribution](distribution.md) for unsigned snapshots with GoReleaser 2.20.7. Verify trusted digests, help and version. Use a private home and the same ordinary login throughout. Install Git and gh or glab on the service PATH. [Probes](decisions.md) used gh 2.108.0 and glab 1.141.0. These observations establish no minimum CLI or OS version.
2. Follow [registration](registration.md) for two repository-scoped GitHub Apps or distinct GitLab project bots. Verify numeric identities, author and branch protections including bypass rules. Keep keys in the system store and Reviewer Git access read-only. GitLab api scope still allows broad writes. Enforce branch protections separately. Worktrees allow native command execution. Trust the project and trigger actors before enabling writes. Keep prompt overrides global.
3. For authorized work, start with `batonic project poll ./checkout --issue 42`. Each pass can write remotely. Inspect `batonic status --issue 42 --once` before opting into [per-user startup](services.md). Use `batonic daemon status` for liveness and `batonic status --history --limit 10` for redacted history.
4. For rotation, drain runs, stop the daemon and confirm exit. Re-register GitLab with both current tokens and unchanged bot IDs. GitHub registration reuses stored App keys by ID. If a key is lost or compromised, revoke it at the provider and keep polling stopped until the original bindings and replacement key are verified. No automatic private-key replacement is assumed. Never substitute a personal token.
5. If startup fails, compare login, PATH, home, IPC ownership and unlocked credential store. For blocked work inspect the saved run, session, head, remote activity and local edits. Preserve trees and follow only the [recovery instructions](polling.md) matching that run. Never replay uncertain writes. Before upgrading, stop automatic startup and back up stopped state including SQLite sidecars. Schema 13 excludes older writers. Restore only compatible binaries and state after reconciliation.

### ACP v1 compatibility

[Standalone probes](decisions.md#experiments-and-limitations) and [Batonic adapter tests](agent-validation.md) have different scope. The latter used macOS arm64 and a local fixture. Codex ACP 2.18.0 with CLI 0.180.0 and Claude Agent ACP 0.120.1 with SDK 0.3.355 resumed by ID. Pi ACP 0.0.36 with Pi 1.11.0 used load with replay. All three exercised tools, permission cancellation and interruption. Antigravity CLI 1.6.4 stopped at authentication before session creation. Its advertised restoration remains unverified. Check real models, long sessions and other operating systems separately.

## Release checklist

The following checks gate stable release and require separate authorization and disposable accounts. Offline reproduction requires none of them.

- [ ] In [#140](https://github.com/xiefenga/batonic/issues/140) record each row, host, OS build, architecture, revision, tool versions, date, expected and observed results, redacted evidence and skips. Include amd64 and arm64. Verify install, paths with spaces, upgrade, migration, rollback and removal.
- [ ] Pair LaunchAgent with Keychain, Task Scheduler with Credential Manager and systemd user service with Secret Service. Follow [service checks](services.md) and the [native credential test](decisions.md) under a dedicated login. Verify synthetic write/read/delete, locked-store failure, login, sleep/wake, same-user IPC, cross-user denial, single writer, child cleanup and restart recovery.
- [ ] For [#23](https://github.com/xiefenga/batonic/issues/23) check organization approval, installation reuse and expiry. Repeat the two-line repair. Compare `git log --format=fuller`, default `git blame`, linked accounts, push events, PR/MR author, reply and independent Reviewer ID at the exact head on both hosts.
- [ ] For [#72](https://github.com/xiefenga/batonic/issues/72) rerun dedicated GitHub acceptance. Check GitLab edition-specific approvals, discussions and merge enforcement. Keep branch, MR and merged-results pipelines and combined CI repair pending until the live GitLab CI hold is explicitly lifted.
- [ ] Require human review of all six cells, supported versions, skips, security restrictions and unresolved failures. Keep stable release blocked while required evidence is missing or a hold remains. Keep merges manual during release verification. Registering a Merger alone grants no authorization.
