# Developing Batonic

These instructions apply to work on Batonic itself.

**Commit or push only when the user explicitly requests that operation.** When a commit is requested, use an English Conventional Commit message with a package scope where useful, such as `fix(workflow): ignore stale approvals`.

## Branch names

Name new development branches `<type>/<short-description>`, such as `feat/interactive-status` or `fix/stale-review`. Use a Conventional Commit type and a short English description in lowercase kebab-case. Omit issue numbers by default. If the name is taken, append a short qualifier to distinguish the work. Link any related issues in the PR body.

## Design references

- For scope, dependencies and exit criteria, consult the [roadmap](docs/roadmap.md). Deliver GitHub first and GitLab in the same first release. Keep isolated probes distinct from implemented features.
- For changes to triggers, review, CI, repairs or user controls, check the [requirements and acceptance scenarios](docs/requirements.md).
- For changes to state, execution, configuration, credentials or recovery, read the relevant section of the [architecture](docs/architecture.md).
- Before changing an integration or choosing a dependency, check the [technical decisions and validation limits](docs/decisions.md). Discuss major new dependencies and architectural layers with the user first.

## Repository layout and package boundaries

Keep one Go module and one binary for the CLI and per-user daemon. Target macOS, Windows and Linux. The table describes the target layout. Create packages only as their implementations become necessary.

| Path | Responsibility |
|---|---|
| `cmd/batonic/` | Wire dependencies, start the program and set the exit status. Keep the entry point thin. |
| `internal/cli/` | Parse commands, validate arguments, interact with users and format output. |
| `internal/ipc/` | Define local requests and responses, client and server transports and current-user access controls. |
| `internal/daemon/` | Manage projects, poll registered platforms, dispatch events, schedule runs, execute actions and recover after restart. |
| `internal/workflow/` | Own Project, Task and Run, the fixed state transitions and the rules for review, CI, repairs and blocking. |
| `internal/agent/` | Share one ACP runtime across coder and reviewer roles. Manage processes, capabilities, sessions, turns, permissions and cancellation. |
| `internal/platform/` | Define the shared repository, issue, pull request and CI facts the workflow consumes. Keep provider-specific semantics in the adapters. |
| `internal/platform/github/` | Use REST and GraphQL for GitHub App authentication, issue routing, PRs, reviews and checks. |
| `internal/platform/gitlab/` | Use GitLab REST for project bots, issues, MRs, approvals, discussions and pipelines. |
| `internal/workspace/` | Prepare, verify, reuse and clean up managed Git worktrees. Leave the user's checkout untouched. |
| `internal/store/` | Own SQLite migrations, transactions, registrations, task progress, run records and recovery data. |
| `internal/config/` | Load defaults, global settings and permitted local project overrides. Validate scopes and values. |
| `internal/credential/` | Access platform credential stores. Keep tokens out of prompts, logs and remote URLs. |
| `internal/prompt/` | Embed Markdown from `templates/`, load user-wide overrides and render prompts. Never load project prompt overrides. |
| `docs/` and `docs/zh/` | Maintain matching English and Simplified Chinese design documents. |
| `.github/workflows/` | Keep cross-platform build and test automation here when introduced. |

### Workflow and scheduling

Keep workflow decisions pure. Given the current state, observed facts and an event, return the next state, intended actions and reasons. Keep platform calls, database access, process management and timers outside `workflow`.

Keep scheduling **inside `daemon`**. The scheduler owns global and per-project capacity, queues, timeouts, retries and backoff. The dispatcher coordinates persistence and execution. Separate these concerns within the package using files such as `scheduler.go`, `dispatcher.go` and `recovery.go`.

Verify publication and CI on the platform. Dual-bot requires native review on the current head. Personal and single-bot use a local receipt from the active independent Reviewer turn bound to the run and full SHA. Never use local review to authorize a merge. An ACP turn ending only indicates that the agent stopped processing a prompt. Only local review uses a constrained result. Keep Coder credentials out of local Reviewer processes. Review and optional CI progress independently. A human makes the merge decision.

### Platform rules

- Use `PullRequest` internally. Preserve PR and MR in platform-specific output. Keep a single fixed workflow and share the ACP runtime across agents.
- Name GitHub Apps and GitLab bot display names using `{username} Batonic {role}` with `Coder` or `Reviewer`. Match actors by numeric ID on the correct host.
- For initial changes and repairs, use the human owner as Git author and the registered Coder as committer. Scope attribution to the managed process. Only the registered Coder pushes, opens PRs/MRs and replies to findings. Keep the Reviewer independent. Default new registrations to personal. Keep existing modes and reject identity drift or credential fallback.
- Match PR/MR authors against the registered Coder ID, issue link, repository, branch and head. Verify the pusher from platform activity in integration tests. Git committer metadata alone cannot establish who authenticated a push.
- Use gh or glab for personal, one Coder bot for single-bot and separate Coder and Reviewer bots for dual-bot. Scope installation tokens to the selected repository and role. Never pass App private keys to agents.
- Verify GitHub reviews by numeric reviewer ID, effective formal verdict and exact head SHA. Ignore aggregate `reviewDecision` and thread resolution as verdicts. A permitted actor can resolve threads after approval. Never widen Reviewer code access or start a repair solely for thread cleanup.
- GitLab dual-bot uses separate project bots. Verify approvals for the current revision and check blocking discussions and supported change requests. Keep GitLab-specific checks out of the GitHub path.
- Report any unverified merge restrictions. Only a separately authorized Merger may submit under existing native safeguards. Keep prompt overrides global only.

## Go conventions

- Use short lowercase package names, `snake_case.go` filenames and Go naming conventions for identifiers. Keep symbols private by default and document exported APIs with Go doc comments.
- Prefer the standard library and concrete types. Pass dependencies explicitly through constructors. Define small interfaces in the consuming package when needed for substitution or testing.
- Keep helpers with their callers. Avoid catch-all utility packages, mutable global state, dependency injection frameworks and speculative provider abstractions.
- Use English for code, comments, CLI defaults, logs, errors, built-in prompts and the README. Keep corresponding files in `docs/` and `docs/zh/` synchronized in the same change. Use English for Batonic's GitHub issues, PRs, reviews, commits, milestones and label descriptions. Respect the language of issues and instructions in projects managed by Batonic.
- Track work in the active [milestone](https://github.com/xiefenga/batonic/milestones). Give issues a type, a priority and testable acceptance criteria. Link implementation PRs to their issues. Apply `batonic::implement` only when intentionally requesting automated work.
- Keep Cobra in `internal/cli`. Construct fresh commands with injected streams and dependencies. Use `RunE`, return errors and leave exit handling to `main`. Avoid global commands, `init()` registration and Viper.
- Use `log/slog` for diagnostics. Reserve stdout for command results. Send foreground diagnostics to stderr. Log only approved metadata, even at debug level. Follow the [M0 decisions](docs/decisions.md#m0-engineering-decisions) for limits and tooling.

## Concurrency, errors and recovery

- Pass `context.Context` through long-running operations. Give each goroutine an owner and an exit path. On cancellation, reap the managed process tree before starting a replacement writer.
- Serialize state changes per task. Allow independent tasks to run concurrently. Enforce one coding writer per task and release execution slots while waiting for external results.
- Persist state and pending actions together in short transactions. Perform external calls outside transactions. Recheck task version, head SHA and control flags before dispatch.
- Retry transient failures with bounded backoff. If a remote write times out, verify its outcome before retrying. Duplicate or replayed events must never duplicate work or consume additional repair rounds.
- Report configuration errors with actionable guidance. Block on permission problems, ambiguous outcomes, exhausted repair limits or invalid transitions. Preserve work and record redacted diagnostics.

## Verification

- Place `*_test.go` files beside the implementation. Use table-driven tests for transitions, optional CI, conflicting signals, stale SHAs, duplicate events, out-of-order delivery and recovery.
- Keep default tests independent of external accounts. Use temporary databases, worktrees, mock servers and test processes for integration tests. Run real end-to-end scenarios separately in dedicated GitHub and GitLab sandboxes. Validate Codex, Claude Code, Pi and Antigravity first.
- Use native Go commands and the standard `testing` package. After Go changes, format with `gofmt` and `goimports`, then run `go build ./...`, `go vet ./...` and `go test ./...`. Run `go test -race ./...` where supported. Once configured, run `golangci-lint run` (v2) and `govulncheck ./...`. Explain any targeted `nolint` exceptions. Report failures and skipped checks.
- Use [sandbox PR #4](docs/decisions.md#private-sandbox-experiment) as the GitHub attribution test case. Check `git log --format=fuller`, default `git blame`, both linked accounts and platform actors. The probe used unsigned commits and did not exercise Batonic or GitLab.
- For documentation-only changes, check local links, bilingual consistency and shared examples. Keep planned behavior distinct from implemented features.
