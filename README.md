# Batonic

Batonic is a local, event-driven orchestrator for coding agents. It follows a GitHub or GitLab issue from implementation through independent review and repairs. A human decides when to merge.

**Current status · GitHub and GitLab foreground workflows.** [Register a trusted checkout](docs/registration.md), then [run one foreground poll](docs/polling.md) with `batonic project poll ./checkout --issue 42`. Repeat the command to review the current revision, observe CI and repair failures. Each pass can run local tools, publish reviews and push code. For repeated passes, opt in with `batonic project enable ./checkout` and start the [foreground daemon](docs/polling.md#foreground-daemon) with `batonic daemon`. From a second terminal, use `batonic daemon status`, `batonic daemon projects`, `batonic daemon tasks`, `batonic daemon reload` or `batonic daemon stop` for [live local control](docs/polling.md#live-daemon-controls). `batonic status` opens a dashboard with contextual task controls. [GitLab registration and credential rotation](docs/registration.md#register-a-gitlab-project) are available. GitLab polling passed a [private sandbox run without CI](docs/gitlab-validation.md). [Live CI validation](https://github.com/xiefenga/batonic/issues/72) is pending. The [roadmap](docs/roadmap.md) tracks the work ahead.

Run `batonic status` from any directory to [inspect local progress](docs/polling.md#check-local-progress) while a poll runs. Use `batonic status --all` for finished tasks or `batonic status --issue 42` for matching workspaces and native session IDs across projects. Use `batonic status --history --limit 10` for a redacted local run history with blocking guidance. Switch between Tasks, Projects and Runs with `1`/`2`/`3`. Press Enter for details, `?` for help and `q` to quit. Use `--once` or redirect stdin or stdout for a single text snapshot. The dashboard refreshes every two seconds and works offline. Recorded runs cannot confirm agent liveness.

**M8 remains open.** See the [release checklist and acceptance matrix](docs/readiness.md) for tested versions, setup, recovery and outstanding native and live checks. Live GitLab CI is on hold.

## First beta

The owner has authorized a preview only. After independent review, passing CI and merge, a separate operator may publish `v0.1.0-beta.1` on [GitHub Releases](https://github.com/xiefenga/batonic/releases). Stable release remains on hold.

Once available, choose the unsigned ZIP for `darwin`, `linux` or `windows` on `amd64` or `arm64`. [Verify its SHA-256 digest](docs/distribution.md#check-before-installing) against a trusted `checksums.txt` before extracting it. Run `./batonic version` and `./batonic --help` (Windows PowerShell `.\batonic.exe version` and `.\batonic.exe --help`). Start with a disposable project. Execution coverage varies by target, and [offline checks](docs/readiness.md) do not certify live provider workflows.

## Build and test

Use Go 1.25 or later. Builds, tests, help and version need no credentials.

```sh
go test ./...
go build -o bin/batonic ./cmd/batonic
./bin/batonic --help
./bin/batonic version
```

On Windows, build with `go build -o bin/batonic.exe ./cmd/batonic` and run `.\bin\batonic.exe --help`.

For local snapshots, see [distribution and upgrades](docs/distribution.md).

## Local checks

Pull requests and pushes to `main` run CI on Linux and Intel macOS. To test Windows and Apple silicon alongside Linux, select **Actions → CI → Run workflow** on GitHub.

Install the tools with the current stable Go release and put the Go binary directory on your `PATH`.

```sh
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
go install golang.org/x/vuln/cmd/govulncheck@v1.11.0
```

Run these checks from the repository root. The lint pass checks both `gofmt` and `goimports` without rewriting files. Use `golangci-lint fmt --diff` to preview formatting changes. Run the race detector on supported platforms with a C compiler.

```sh
go build ./...
go vet ./...
go test ./...
golangci-lint config verify
golangci-lint run
go test -race ./...
govulncheck ./...
```

## Planned workflow

1. Register a trusted repository and enable polling. An authorized teammate assigns issue #42 to you and adds `batonic::implement`.
2. The Coder works in a separate Git worktree, tests and pushes the change, then opens a GitHub pull request (PR) or GitLab merge request (MR). It adds `Closes #42` where supported.
3. An independent Reviewer checks the exact head commit locally or via native review. Batonic tracks optional CI in parallel.
4. When review or CI calls for changes, the original Coder session reads the threads and job logs, fixes the code and updates the same branch. The Reviewer resumes its own session by default. Each new head needs fresh checks.
5. By default, you merge on the platform. In dual-bot mode with [confirmation enabled](docs/polling.md), press `m` in the dashboard or run `batonic task merge 42` to review and confirm one revision. For automatic merging, review the [scope and effect on existing tasks](docs/polling.md) before opting in a project or pressing `a` for a single task. Batonic reports whether the issue closed. Repository approval and merge rules still apply.

The workflow is fixed. Configuration controls which agent runs each role, re-review behavior, CI and execution limits.

## Identities and validation

From a trusted checkout, run `batonic project register .` after signing in with `gh` or `glab`. New projects default to **personal**. Your login commits, pushes and opens changes and may also have access to other repositories or permission to merge. Check protections before polling. Use `batonic project register . --identity single-bot --owner alex` for a dedicated Coder. Both modes use an independent local Reviewer without Coder credentials. A local pass does not approve a PR or MR. Merge on the platform.

Use `batonic project register . --identity dual-bot --owner alex` for native review. Existing registrations stay dual-bot. See [setup and validation](docs/registration.md) for GitLab token input, trusted hosts and live checks.

| Platform | Coder | Reviewer | Agent tools |
|---|---|---|---|
| GitHub | Dedicated Coder App | Independent Reviewer App with read-only code access | Git and `gh` |
| GitLab | Project access token bot | Separate project access token bot | Git and `glab` |

GitHub App names and GitLab bot display names follow `{username} Batonic {role}`, for example `alex Batonic Coder` and `alex Batonic Reviewer`. Dual-bot GitHub setup guides users through installing both Apps on selected repositories.

In dual-bot mode the following attribution applies. The issue stays assigned to the human owner, who is the Git author of new changes and repairs. The Coder bot commits, pushes, opens the PR/MR and replies to findings. The independent Reviewer bot requests changes or approves. If bot authentication fails, work pauses. Batonic never switches accounts on failure.

In a [private GitHub sandbox](docs/decisions.md#private-sandbox-experiment), PR #4 showed both identities on two commits. Default `git blame` attributed both lines to the owner. GitHub recorded the Coder bot as the pusher and PR author. PR #3 separately verified review, repair and approval. The Coder resolved the thread after approval because the Reviewer lacked permission. Batonic repeated the attribution checks in [sandbox PR #5](docs/github-validation.md) using the GitHub adapter and a managed worktree. The GitLab run also verified both commits, blame, push activity and MR authorship. Signed commits and autonomous end-to-end runs still need testing.

## Local operation and trust

One Go binary provides a CLI and a per-user daemon for macOS, Windows and Linux. The daemon manages multiple projects with SQLite and launches local Agent Client Protocol (ACP) servers. The first validation cohort is Codex, Claude Code, Pi and Antigravity. Users supply Git, the relevant platform CLI, agents and credentials.

Settings live under `~/.batonic/` by default. Managed repositories need no Batonic files. Only user-wide overrides can replace built-in prompts.

Enable only trusted projects. Authorized teammates can trigger work on your machine. A worktree isolates file changes but provides no command sandbox. The default [Codex setup](docs/polling.md#codex-acp) gives the Coder full access outside the worktree without approval. The Reviewer gets read-only filesystem access and networking. Other adapters inherit native permissions by default. Additional permission requests or human input pause the task. Check branch protections separately to enforce human-only merges.

## Design documents

| English | 简体中文 |
|---|---|
| [Release readiness](docs/readiness.md) | [发布准备](docs/zh/readiness.md) |
| [Distribution and upgrades](docs/distribution.md) | [分发与升级](docs/zh/distribution.md) |
| [Per-user startup](docs/services.md) | [用户级启动](docs/zh/services.md) |
| [Project registration](docs/registration.md) | [项目注册](docs/zh/registration.md) |
| [Foreground polling](docs/polling.md) | [前台轮询](docs/zh/polling.md) |
| [Requirements and acceptance criteria](docs/requirements.md) | [需求与验收标准](docs/zh/requirements.md) |
| [Architecture](docs/architecture.md) | [架构设计](docs/zh/architecture.md) |
| [Technical decisions and validation](docs/decisions.md) | [技术选型与验证](docs/zh/decisions.md) |
| [ACP adapter validation](docs/agent-validation.md) | [ACP 适配器验证](docs/zh/agent-validation.md) |
| [GitHub sandbox validation](docs/github-validation.md) | [GitHub 沙箱验证](docs/zh/github-validation.md) |
| [Development roadmap](docs/roadmap.md) | [开发路线图](docs/zh/roadmap.md) |

## License

Batonic is licensed under the [Apache License 2.0 (Apache-2.0)](LICENSE).
