# Batonic development roadmap

[Home](../README.md) · [Requirements](requirements.md) · [Architecture](architecture.md) · [Decisions and validation](decisions.md) · [简体中文](zh/roadmap.md)

New projects default to `personal` with a host-specific CLI login. Both personal and `single-bot` (Coder only) use independent local review. Existing projects retain `dual-bot` with two platform identities and native review. All modes stop on host, repository or numeric actor mismatch. See [registration](registration.md) and the [local review trust boundary](architecture.md#local-review-evidence-and-trust-boundary).

**Current position — M0, M1, M3 and M4 complete.** M2 still needs [#23](https://github.com/xiefenga/batonic/issues/23). M5 is in progress. M6 implementation is complete with live and cross-platform validation pending. M7 is complete with offline recovery verified. M8 is in progress. Standalone [integration experiments](decisions.md) inform the design. A milestone passes when Batonic itself meets its exit criteria.

M1 and M2 can proceed in parallel after M0. M3 uses both implementations. Its sandbox results do not establish M2 branch protection or organization approval. Run the first GitHub workflow in the foreground for one project. Add GitLab before scaling to a global daemon. Cover macOS, Windows and Linux throughout development.

Use this roadmap for scope and acceptance. Break the active milestone into GitHub Issues with reproducible tests and link implementation PRs to them. Keep ticket status in GitHub. Future milestones can be refined as results arrive.

Use English for GitHub collaboration. Each [issue](https://github.com/xiefenga/batonic/issues) belongs to a [milestone](https://github.com/xiefenga/batonic/milestones) and carries a `type:*` and a `priority:*` label. Reserve `batonic::implement` for explicit dispatch.

## M0 · Engineering foundation

- [x] Establish the Go module, CLI entry point, help and version tests, design documents and development conventions.
- [x] Select the [M0 tools and license](decisions.md#m0-engineering-decisions).
- [x] [M0-1](https://github.com/xiefenga/batonic/issues/1) · P0 · Add the Apache-2.0 license and link it from the README.
- [x] [M0-2](https://github.com/xiefenga/batonic/issues/2) · P0 · Introduce Cobra while preserving help, version and exit behavior.
- [x] [M0-3](https://github.com/xiefenga/batonic/issues/3) · P1 · Adopt structured logging with `log/slog` and test output separation and redaction.
- [x] [M0-4](https://github.com/xiefenga/batonic/issues/4) · P0 · Configure formatting, vet and golangci-lint v2.
- [x] [M0-5](https://github.com/xiefenga/batonic/issues/5) · P0 · Add cross-platform GitHub Actions, race and vulnerability checks, and Dependabot.

M0-1 is independent. M0-3 and M0-4 follow M0-2. M0-5 follows M0-4.

**Exit** — Build, test and display help and version on all three systems without external credentials. Complete all five tasks and pass the automated checks.

## M1 · ACP runtime

[Adapter validation](agent-validation.md) · [macOS CI coverage](https://github.com/xiefenga/batonic/issues/35)

- [#11](https://github.com/xiefenga/batonic/issues/11) · Start a configured ACP server, negotiate capabilities, drain stdio, handle exits and reap the process tree on timeout or cancellation.
- [#14](https://github.com/xiefenga/batonic/issues/14) · [#15](https://github.com/xiefenga/batonic/issues/15) · Create sessions, retain exact IDs, implement `session/resume` and `session/load` with replay, and distinguish turn completion from task completion.
- [#16](https://github.com/xiefenga/batonic/issues/16) · Validate Codex first, then Claude Code, Pi and Antigravity. Record versions, file edits, terminal calls, permission inheritance, extra requests, multi-turn behavior and interruptions per agent.

**Exit** — Create A, exit, create B and restore A in a third process. Continue the original task. A missing ID or permission conflict must block safely. Record unsupported capabilities explicitly.

## M2 · GitHub registration, identity and workspaces

[Registration guide](registration.md) · [Sandbox evidence](github-validation.md)

- [#17](https://github.com/xiefenga/batonic/issues/17) · [#18](https://github.com/xiefenga/batonic/issues/18) · [#22](https://github.com/xiefenga/batonic/issues/22) · Load global settings and permitted local overrides. Detect the Git remote, verify the owner, check dependencies and persist project registration in SQLite.
- [#13](https://github.com/xiefenga/batonic/issues/13) · [#19](https://github.com/xiefenga/batonic/issues/19) · [#20](https://github.com/xiefenga/batonic/issues/20) · [#21](https://github.com/xiefenga/batonic/issues/21) · Guide Manifest registration, installation and repository selection. Register both Apps using `{username} Batonic {role}`. Store keys securely, scope and renew tokens, isolate Git and `gh`, and diagnose missing branch protections.
- [#12](https://github.com/xiefenga/batonic/issues/12) · [#23](https://github.com/xiefenga/batonic/issues/23) · Prepare separate coding and review worktrees, reuse stable paths and preserve dirty workspaces. Test organization approval, installation reuse and a run spanning token expiry.
- [#23](https://github.com/xiefenga/batonic/issues/23) · Reproduce [sandbox PR #4](decisions.md#private-sandbox-experiment) through Batonic. Check two commits with `git log --format=fuller` and `git blame`, then compare linked accounts, repository activity and the PR author.

**Exit** — Verify human Git author, Coder bot committer, push and PR identities, email mapping, signing requirements, bot IDs, repository scope and Reviewer push rejection. Confirm protected targets reject bot writes and merges in a capable sandbox. Warn on unverifiable enforcement. Leave the user’s checkout intact.

## M3 · GitHub issue to PR

[Foreground polling](polling.md) · [Sandbox acceptance](issue-validation.md)

- [#39](https://github.com/xiefenga/batonic/issues/39) · [#42](https://github.com/xiefenga/batonic/issues/42) · Implement Project, Task and Run persistence, pure workflow decisions, pending actions and per-issue deduplication.
- [#40](https://github.com/xiefenga/batonic/issues/40) · Poll issues, verify owner, `batonic::implement` and actor permissions, then report skipped work with reasons.
- [#41](https://github.com/xiefenga/batonic/issues/41) · [#43](https://github.com/xiefenga/batonic/issues/43) · [#44](https://github.com/xiefenga/batonic/issues/44) · Render built-in or global coding prompts. Start a real Coder, save the session before prompting and bound continuation turns. Discover one PR using closing references, author, branches and SHA.

**Exit** — Ten polls of one authorized issue produce one task and one tested PR. Verify default and non-default targets. Ambiguous results pause without duplicate writes.

## M4 · GitHub review and repair

[Review and repair validation](review-validation.md)

- [#51](https://github.com/xiefenga/batonic/issues/51) · Run the Reviewer at the exact SHA. Check numeric identity, formal verdicts, stale and dismissed reviews. Display remaining thread requirements independently.
- [#52](https://github.com/xiefenga/batonic/issues/52) · Track Checks, statuses and Actions concurrently. Implement `auto`, `required` and `disabled`. Test delayed creation, absent CI, code failures and infrastructure errors.
- [#53](https://github.com/xiefenga/batonic/issues/53) · [#54](https://github.com/xiefenga/batonic/issues/54) · [#55](https://github.com/xiefenga/batonic/issues/55) · Add review and repair prompts. Resume the original Coder, verify a new head, support `resume` and `fresh` re-reviews and cap automatic repairs at three by default.
- [#56](https://github.com/xiefenga/batonic/issues/56) · [#57](https://github.com/xiefenga/batonic/issues/57) · [#58](https://github.com/xiefenga/batonic/issues/58) · Track merge and issue state, verify cleanup and combine both failures in one repair. The sandbox run verified a native test failure and a human merge.

**Exit** — A real agent handles simultaneous review and CI failures in one repair. Verify re-approval, human merge, issue state and safe cleanup. Start internal GitHub trials after this gate.

## M5 · GitLab integration

- [x] [#67](https://github.com/xiefenga/batonic/issues/67), [#68](https://github.com/xiefenga/batonic/issues/68), [#69](https://github.com/xiefenga/batonic/issues/69), [#70](https://github.com/xiefenga/batonic/issues/70) · Revision verdicts, registration, issue and MR links, review and pipeline evidence. Verified with fixtures.
- [x] [#74](https://github.com/xiefenga/batonic/issues/74), [#76](https://github.com/xiefenga/batonic/issues/76) · Identity isolation, interrupted run recovery and managed bare repositories for self-hosted development.
- [x] [#85](https://github.com/xiefenga/batonic/issues/85) · M5-7 · P0 · Trusted origins, Git remotes and project identity behind reverse proxies. Verified with local servers.
- [x] [#86](https://github.com/xiefenga/batonic/issues/86) · M5-8 · P0 · Explicit HTTP consent, internal IPv4 addresses and custom ports. Git and glab verified with local fixtures. Live validation pending.
- [x] [#87](https://github.com/xiefenga/batonic/issues/87) · M5-9 · P1 · Project-scoped private CAs, self-signed certificates and IPv6. Verified REST, Git and glab with local fixtures. Live validation pending.
- [x] [#71](https://github.com/xiefenga/batonic/issues/71) · Foreground coding, MR review, CI, combined repairs and cleanup after human merge. Tested offline.
- [x] [#92](https://github.com/xiefenga/batonic/issues/92) · Verify compact GitLab approval and withdrawal responses and start independent reviews after uncertain outcomes. Tested offline. The no-CI run verified approval recovery.
- [x] [#94](https://github.com/xiefenga/batonic/issues/94) · Recorded the [GitLab CE 19.7 sandbox run without CI](gitlab-validation.md), including attribution, branch protections, repair, human merge and cleanup.
- [ ] [#72](https://github.com/xiefenga/batonic/issues/72) · Validate live CI, merged results pipelines and edition-dependent behavior. Rerun the dedicated GitHub sandbox scenarios. M6 can proceed in parallel while M5 remains open until full acceptance.

**Exit** — Complete a real issue, MR, blocking discussion, repair, re-review and human merge. Test with and without CI. Report deployment-specific limitations and rerun GitHub scenarios.

## M6 · Global daemon and scheduling

- [x] [#83](https://github.com/xiefenga/batonic/issues/83) · Inspect local task and run snapshots with `batonic status`.
- [x] [#95](https://github.com/xiefenga/batonic/issues/95) · Foreground polling uses the in-process scheduler. It serializes each task and fairly schedules GitHub and GitLab runs within global and project limits. Verified [offline](polling.md).
- [x] [#98](https://github.com/xiefenga/batonic/issues/98) · One [foreground daemon](polling.md#foreground-daemon) per user polls opted-in projects independently and joins workers on shutdown. Tested offline.
- [x] [#101](https://github.com/xiefenga/batonic/issues/101) · Rotate private, redacted [daemon diagnostics](polling.md#daemon-diagnostics) with age and backup limits. Tested offline.
- [x] [#102](https://github.com/xiefenga/batonic/issues/102) · Inspect live status, project preferences and tasks and stop gracefully over [account-only IPC](polling.md#live-daemon-controls). Change preferences while stopped.

**Exit** — Offline tests on macOS arm64 covered three mixed GitHub and GitLab projects. Waiting for CI freed capacity for two projects to use two slots each, reaching the global limit of four. A project failure left others running. Linux and Windows cross-compiled. Native tests there and live validation remain open.

## M7 · Reliability and recovery

- [x] [#99](https://github.com/xiefenga/batonic/issues/99) · Retry sessionless Coder and Reviewer startup failures explicitly with version and revision checks.
- [x] [#105](https://github.com/xiefenga/batonic/issues/105) · Reconcile unfinished claims, process exit, exact sessions, worktrees and remote effects after crashes or wake.
- [x] [#106](https://github.com/xiefenga/batonic/issues/106) · [#120](https://github.com/xiefenga/batonic/issues/120) · Stop on lost authorization or revision conflicts, reconcile uncertain writes and bound platform read retries independently of repairs.
- [x] [#107](https://github.com/xiefenga/batonic/issues/107) · [#119](https://github.com/xiefenga/batonic/issues/119) · Persist task pause, resume and cancellation, reap process trees safely and retry repair session startup explicitly.
- [x] [#125](https://github.com/xiefenga/batonic/issues/125) · [#122](https://github.com/xiefenga/batonic/issues/122) · Show recorded phases, verified prompt activity, task controls and recovery diagnostics in the read-only task overview.
- [x] [#108](https://github.com/xiefenga/batonic/issues/108) · Reload validated settings, preserve task session bindings and apply redacted log retention.
- [x] [#127](https://github.com/xiefenga/batonic/issues/127) · Show searchable issue titles, current-head review and CI progress, and the three latest local events in the offline task overview.
- [x] [#109](https://github.com/xiefenga/batonic/issues/109) · Show bounded run history and redacted blocking guidance. Verify [all eight recovery scenarios](polling.md#m7-offline-recovery-checks) offline for both providers.

**Exit** — Inject crashes around claim, coding, push, PR/MR creation, review, CI, repair and merge. Recovery preserves changes, avoids duplicate work and blocks on uncertainty.

## M8 · Distribution and first release

- [x] [#133](https://github.com/xiefenga/batonic/issues/133) · Reduce repeated Git setup in [offline daemon tests](decisions.md#profiling-offline-daemon-tests) via [#134](https://github.com/xiefenga/batonic/pull/134).
- [x] Compare Windows CI timing. The matched [base](https://github.com/xiefenga/batonic/actions/runs/52548018688/job/162613179391) and [#134](https://github.com/xiefenga/batonic/actions/runs/52553104773/job/162613160502) jobs started two seconds apart. Daemon tests took 407.637 s and 317.585 s respectively, with job totals of 817 s and 794 s. Run variability prevents a guaranteed speedup.
- [x] [#135](https://github.com/xiefenga/batonic/issues/135) · Provide [per-user startup templates and offline lifecycle tests](services.md).
- [ ] Verify login, sleep and background service setup, IPC, system credentials, paths with spaces, process cleanup and restart recovery on each OS.
- [x] [#136](https://github.com/xiefenga/batonic/issues/136) · Build [GoReleaser snapshots and verify offline upgrades](distribution.md).
- [ ] Verify native installation and upgrades on remaining targets, including service and schema compatibility.
- [x] [#137](https://github.com/xiefenga/batonic/issues/137) · Document [release readiness](readiness.md) and extend offline acceptance tests.
- [x] [#142](https://github.com/xiefenga/batonic/issues/142) · Record partial acceptance results from the [2026-12-30 local checks](readiness.md#local-checks-on-2026-12-30).
- [x] [#144](https://github.com/xiefenga/batonic/issues/144) · Record [Windows and WSL 2 offline evidence](readiness.md#windows-and-wsl-2-on-2026-12-30). Only the `v0.1.0-beta.1` preview is authorized after independent review, passing CI and merge. Stable release remains on hold.
- [ ] [#140](https://github.com/xiefenga/batonic/issues/140) · Complete native and live acceptance for both providers on all three operating systems. Live GitLab CI remains on hold.

**Exit** — Run the [acceptance scenarios](requirements.md) across both platforms on macOS, Windows and Linux. Record verified versions and any limitations before publishing a stable release.
