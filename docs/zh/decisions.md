# 技术选型与验证

[项目首页](../../README.md) · [需求与验收标准](requirements.md) · [架构设计](architecture.md) · [开发路线图](roadmap.md) · [English](../decisions.md)

新项目默认 `personal`，使用指定主机的个人 CLI 登录。`single-bot` 只注册 Coder，二者使用独立本地评审。`dual-bot` 使用两个平台身份并要求原生评审。升级后旧项目仍为双机器人。所有模式都按主机、仓库和数字用户 ID 核验，失败时停止。详见[注册](registration.md)和[本地评审信任边界](architecture.md#本地评审证据与信任边界)。

本文记录首版已选方案、选择依据和验证边界。下述实验在独立环境执行，不能据此认定 Batonic 已经实现对应能力。

## 1. 一个本机 Daemon 管理多个项目

| 决策 | 理由与代价 |
|---|---|
| Go 单二进制，CLI 与 Daemon 共用程序 | 主要工作是轮询、进程管理、并发控制和协议通信。用户另行提供 Git、glab、ACP Server 与凭据 |
| 模块化单体，进程内事件调度 | 同一用户的项目共享并发限制。首版无需消息队列、独立控制服务或公网 Webhook |
| SQLite | 持久化项目注册、任务进度、会话引用和执行记录。单机恢复直接，跨机器互斥需要另行设计 |
| GitHub / GitLab 出站轮询 | 适用于本地开发机，休眠或断网后可以补查。代价是发现延迟和 API 用量 |
| macOS、Windows、Linux 同为首版目标 | 核心业务逻辑共享，分别验收后台运行、IPC、凭据存储、路径和子进程树回收 |

### M0 工程选型

以下决策指导 [M0 开发](roadmap.md)。CLI 使用 Cobra。项目采用 [Apache-2.0](../../LICENSE) 许可证。

| 领域 | 方案与理由 |
|---|---|
| 命令行 | Cobra 支持多级命令与共享参数。参数解析和输出放在 `internal/cli`。用显式 Go 结构体定义配置，便于检查允许覆盖的字段。M2 再选解析库，不引入 Viper。 |
| 运行诊断 | 使用标准库 `log/slog`，支持 DEBUG、INFO（默认）、WARN、ERROR。正常结果写入 stdout，前台诊断以可读文本写入 stderr。Daemon 将[私有 JSON Lines 日志](polling.md#daemon-诊断)写入配置的主目录下的 `logs/`。单文件限制为 20 MiB，最多五份备份，默认保留七天。 |
| 数据边界 | 记录事件名及项目、任务、运行 ID 等标识。即使在 DEBUG 下也不记录凭据、带凭据的 URL、环境变量、Prompt、Agent 回复、ACP 原始消息、子进程原始输出及 Issue、审查或 CI 正文。任务历史保存在 SQLite。 |
| 许可证 | [Apache-2.0](https://www.apache.org/licenses/LICENSE-2.0) 支持商业集成，包含明确的专利授权。 |
| 构建与测试 | 使用 Go 原生命令和 `testing`，暂不增加任务运行器或测试框架。M8 引入 GoReleaser。 |
| 依赖维护 | 使用 Dependabot 更新 Go Modules 和 GitHub Actions。将 Action 固定到完整提交 SHA。 |

前台 CLI 默认使用 INFO。调用方可在构造日志处理器时显式启用 DEBUG。当前事件为 `cli.execute`（DEBUG）、`cli.invalid_arguments` 和 `cli.output_failed`（ERROR）。前台 Daemon 报告带项目 ID 的 `daemon.poll_failed`（ERROR）、`daemon.task_blocked` 和 `daemon.gitlab_http`（WARN）。仅允许时间、级别、固定事件名、固定用法提示及无符号整数 `project_id`、`task_id`、`run_id`。Daemon 还报告启动和停止（INFO）、轮询开始（DEBUG）、启动失败（ERROR）和文件日志故障（ERROR，仅标准错误）。所有命令均不记录原始参数或错误正文。仅 Daemon 写日志文件。

### M0 自动化检查

在 PR、推送到 `main` 和手动触发时运行 GitHub Actions。同一 PR 有新提交时取消过时的运行。设置超时，仅授予仓库内容读取权限。常规检查无需真实账号、密钥或付费模型，真实集成实验单独运行。

- 在 Linux、macOS 和 Windows 上构建、执行 vet 和测试，并验证帮助与版本命令。使用 `go.mod` 指定的最低 Go 系列（当前 1.25）的最新补丁版本，Linux 额外检查 Go 稳定版。矩阵中单个平台失败时，其余平台继续执行。
- 在 Linux 上检查 `gofmt` 和 `goimports`，运行 golangci-lint v2，单独执行数据竞争检测和 `govulncheck`。初期不设覆盖率门槛。
- 启用 `errcheck`、`staticcheck`、`ineffassign`、`unused`、`bodyclose`、`contextcheck`、`errorlint`、`nilerr`、`noctx`、`durationcheck` 和 `nolintlint`。各平台独立执行 `go vet`，lint 中省略重复的 `govet`。

SQLite 驱动、系统凭据库及各平台服务安装方式仍需验证。首版可以先以前台 Daemon 完成闭环。

### 离线守护进程测试性能分析

在 macOS 或 Linux 上，先将 `REAL_GIT` 设为获准使用的 Git 可执行文件的绝对路径，再加入临时脚本。两个版本使用同一台机器、相同的工具版本、可用的命令行工具和并行度。测试会清除继承的 Git 变量，因此每次调用都由脚本设置 Trace2。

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

对比测试通过时包级的 `Elapsed` 秒数和包含子进程的 Git 启动总次数。原始跟踪文件仅供本地使用，记录汇总后删除临时目录。通过 PR 的原生 Windows 作业分别核对包耗时和作业耗时。本地结果不能证明已满足发布条件或通过真实平台验证。

## 2. 固定流程，按外部事件推进

首版只实现 Issue → 编码 → PR/MR → 审查与可选 CI → 原会话返修 → 人工决定是否合并。流程转换写在 Go 中。配置可改变 Agent、复审策略和限制，不能新增节点或选择另一条工作流。

Issue 在编码、等待 CI、返修和等待人工合并期间都可能保持开放。Batonic 因此用 Task 记录阶段，每次用当前版本的外部事实推进。用表驱动测试覆盖重复、迟到、乱序以及恢复后重新观察到的事件。不要求永久存储所有事件或引入工作流 DSL。

### 从 Symphony 借鉴什么

[Symphony 规范](https://github.com/openai/symphony/blob/be10a1b79df723d6d7612b5651c8522704dafb2e/SPEC.md#L46-L70) 提供了工单轮询、派发前复核、有限连续 Turn、异常退避与工作区管理的参考。Batonic 需要跨角色管理指定会话，核对当前 PR/MR 的审批和 CI，并在等待期间停止派发编码任务。

在所研究的固定版本中，[AgentRunner](https://github.com/openai/symphony/blob/be10a1b79df723d6d7612b5651c8522704dafb2e/elixir/lib/symphony_elixir/agent_runner.ex) 可在一次运行内复用线程，[协议实现](https://github.com/openai/symphony/blob/be10a1b79df723d6d7612b5651c8522704dafb2e/elixir/lib/symphony_elixir/codex/app_server.ex) 在新派发时创建线程。此前在 macOS arm64 上用模拟 GitLab 和 Codex 端点运行首次派发、自动再派发与重启后派发，每次最多两轮，观察到 3 次 thread/start、6 次 turn/start、0 次 thread/resume。该实验只说明此版本和测试路径的表现。Batonic 选择自有调度器并显式持久化恢复所需的身份。

## 3. 使用 ACP v1 接入 Coding Agent

首版使用 [Agent Client Protocol](https://agentclientprotocol.com/protocol/v1/overview) 的 JSON-RPC stdio 传输，Go 客户端选用 [coder/acp-go-sdk](https://github.com/coder/acp-go-sdk)。用户在本机注册 ACP Server 命令。Codex、Claude Code 等可以通过现有适配器接入，OpenCode 等可直接提供 ACP Server。

首批验证 Codex、Claude Code、Pi 和 Antigravity，优先用 Codex 跑通。下表保留历史实验范围。

原生接口能更早提供专属功能，例如 Codex App Server 的结构化输出和详细权限控制。Batonic 只需协调执行生命周期，并通过平台 API 核验结果，首版不为每种 Agent 再维护原生客户端。代价是增加部分适配器依赖，需要验证具体版本的能力和错误语义。

- [会话恢复](https://agentclientprotocol.com/protocol/v1/session-setup)优先使用不回放历史的 `session/resume`，兼容 `session/load`。Coder 和默认复审角色必须支持至少一种精确恢复方式。只用 `fresh` 的 Reviewer 可不要求恢复能力。
- [回合结束](https://agentclientprotocol.com/protocol/v1/prompt-turn)只说明 Agent 停止处理当前 Prompt。按外部事实决定完成、等待、继续或阻塞，不要求固定业务输出。
- [会话配置选项](https://agentclientprotocol.com/protocol/v1/session-config-options)由不同 Agent 暴露。直接启动 Codex 时采用[按角色设置的权限](polling.md#codex-acp)，其他启动器默认继承实际设置，支持全局显式覆盖。遇到[权限请求](https://agentclientprotocol.com/protocol/v1/tool-calls)不统一自动批准。
- 同一角色的复审默认复用会话以保留问题背景。需要独立重新检查时可选 `fresh`。无论是否复用，Reviewer 都要重新核对当前提交，不能继承 Coder 的对话。

### 已有实验及限制

在 macOS arm64 上用真实 Agent 进程与本地模拟模型做 ACP v1 实验。先建立 A 会话并退出，再创建干扰会话 B，第三个进程按 A 的 ID 恢复。检查发给模拟模型的下一轮请求，确认包含 A 的提问和回答且不含 B 的标记。下表记录当时版本，不能当作跨平台兼容性承诺。

| 接入端 | 实验版本 | 已确认 |
|---|---|---|
| [Codex ACP](https://github.com/agentclientprotocol/codex-acp) | 2.18.0，Codex CLI 0.180.0 | resume、load 跨进程恢复，无效 ID 报错，生成中取消 |
| [Claude Agent ACP](https://github.com/agentclientprotocol/claude-agent-acp) | 0.120.1，Agent SDK 0.3.355 | 同上 |
| [OpenCode](https://opencode.ai/docs/acp/) | 1.19.6 | 同上。无效 ID 的错误码与前两者不同 |
| [Pi ACP](https://github.com/svkozak/pi-acp) | 0.0.36，Pi 1.11.0 | load 跨进程恢复，发布版握手未声明 resume |
| [Antigravity](https://antigravity.google/docs/ide/extensions/acp/) | 1.6.4 | 握手声明 load 和 resume |
| [Grok Build](https://docs.grok.com/build/cli/headless-scripting) | 1.0.121 | 握手声明 load 和 resume，特定会话类型有限制 |
| [Cursor CLI](https://zed.dev/acp/agent/cursor) | 2026.12.23 | 握手声明 load，未声明 resume |

Go SDK v0.20.0 根包测试通过。上述跨进程探针直接使用 JSON-RPC，仍需验证 Go 客户端、真实模型、压缩后的长会话、真实工具操作与进程异常退出。

权限实验使用独立临时配置。[Codex ACP](https://github.com/agentclientprotocol/codex-acp/blob/main/docs/permissions.md) 与 Claude Agent ACP 的新会话能读取原生权限设置。修改默认值后，旧会话分别保留了 `read-only` 与 `acceptEdits`，新会话采用变更后的配置。OpenCode 的 `mode` 可指 `build` 或 `plan`。这些测试核对了会话报告的选项，尚未证明操作系统权限隔离或所有工具都能无人值守执行。

## 4. GitHub 身份与审查核验

### 选型

先跑通 GitHub，首版发布前让 GitLab 覆盖相同核心流程。Daemon 直接读取 GitHub REST 和 GraphQL，Agent 使用 Git、`gh` 和 `gh api`。[开发者持有的两个 App](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/authenticating-as-a-github-app-installation) 提供独立身份，无需托管签名服务。禁止在二进制中分发共享私钥。两个代表同一用户的令牌无法实现独立审批。

双机器人模式使用两个 App，按 `{username} Batonic {role}` 命名。可复用已有授权，每个仓库仍需核验。[私有 App](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/making-a-github-app-public-or-private) 只能安装到所属账号，注册时需提示组织策略和管理员审批要求。

### GitHub App 密钥存储

凭据包通过 [go-keyring](https://github.com/zalando/go-keyring/tree/v0.2.9) 访问当前用户的系统凭据库。每条记录的服务名为 `Batonic`，账号为 `github.com/<owner-id>/<app-id>/<role>`。SQLite 仅保存此引用。凭据库不可用或已锁定时，Batonic 会阻止密钥访问，绝不改用明文文件。

- macOS 需要解锁登录钥匙串，并允许通过 `/usr/bin/security` 访问。
- Windows 需要在同一用户会话中使用凭据管理器。单条通用凭据可存储的密钥不超过 2,560 字节。
- Linux 需要在用户的 D-Bus 会话中运行 Secret Service，并解锁登录集合。

默认测试使用内存替身。验证原生凭据库时，在测试进程环境中设置 `BATONIC_TEST_KEYRING=1`，运行 `go test -count=1 -run '^TestNativeKeyring$' ./internal/credential`。测试会使用全新的随机账号写入模拟多行数据，读回后删除。macOS arm64 已通过原生读写测试，Windows 和 Linux 仍待验证。

### 私有沙箱实验

2026-12-27，在一个个人私有仓库中通过独立脚本、Git HTTPS、`gh` 2.108.0 和真实 GitHub API 实验。两个私有 App 均只安装到该仓库。实验验证了平台行为，未运行 Batonic Daemon 或自主编码 Agent。三个 PR 均保持开放。两个 App 沿用原实验名称。

PR #2 的 Git 作者和提交者均为本人，PR #3 两者均为 Coder Bot。**PR #4 验证了选定的方案 C**，分别使用 Owner 和 Coder Bot 各自的 GitHub noreply 邮箱。前两种组合仅用于对照，不提供相应的配置选项。

| 验证项 | 实际观察 | 设计结论 |
|---|---|---|
| [App Manifest](https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest) | 本机回调成功交换 App 凭据。仅传 `hook_attributes.active: false` 时提示缺少 URL，省略 `hook_attributes` 后成功 | 省略 Webhook 配置。创建和安装分开确认，可能需要二次验证。引导用户将默认的全部仓库改为指定仓库 |
| [身份认证](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app) | App JWT 传入 `GH_TOKEN` 返回 401，HTTP Bearer 成功。两个安装均成功签发限定沙箱的一小时令牌，主动撤销后访问返回 401 | 通过 HTTP 交换 JWT，向 `gh` 提供安装令牌，Git HTTPS 使用隔离的 `GIT_ASKPASS`，保留必要代理设置 |
| Issue #1 | App 读到负责人、触发标签、时间线操作者和仓库权限。PR #3 的 `Closes #1` 建立了 `closingIssuesReferences` 关联 | 分别核验指派与加标签权限。依赖关闭关键词前检查[目标分支规则](https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/linking-a-pull-request-to-an-issue) |
| 本人 PR #2 | 作者自审返回 422。Reviewer App 批准 `4977cf7` 后，推送 `bc3def9` 仍保留旧批准，随后 Bot 单独批准新版本 | 每次都要核对审查提交与当前 Head SHA |
| 双 App PR #3 | Coder 克隆、提交、推送并创建 PR。Reviewer 在 `c2f492c` 发起行级讨论并请求修改。Coder 推送 `b4d36b1` 并回复。Reviewer 批准新版本 | 提交[原生 Review](https://docs.github.com/en/rest/pulls/reviews) 时指定 `commit_id`，按正式结论决定返修 |
| [GraphQL 核验](https://docs.github.com/en/graphql/reference/pulls) | 两个已批准 PR 的 `reviewDecision` 均为 null。REST 与 GraphQL 的登录名相差 `[bot]` 后缀，数字 ID 一致 | 用 REST 用户 ID 与 GraphQL Bot 的 `databaseId` 匹配。整体结论为空时仍需读有效 Review |
| 解决讨论 | 已过时的讨论在批准后仍开放。Reviewer 看到 `viewerCanResolve: false`，实际操作返回 `FORBIDDEN`。Coder 在复审通过后成功解决 | 保持 Reviewer 代码只读，单独显示仓库剩余要求。讨论本身不触发新 Run |
| CI | PR #2 和 #3 的四次 Actions 均成功，Coder 通过 `gh run view --log` 读取 Job 日志 | 样例只验证事件触发与身份，仍需真实失败任务验证错误分类 |
| PR #4 · Git | `git log --format=fuller` 显示 `66f9fec` 和 `82221f4` 的作者均为本人，提交者均为 Coder Bot。第二次提交仅修改 `attribution.txt` 的第二行。默认 `git blame` 显示两行分别来自两次提交，作者均为 Owner | 返修沿用相同的署名规则 |
| PR #4 · GitHub | PR 提交列表用两个头像分别标识 Owner（authored）和 Coder Bot（committed）。REST 正确关联两个账号，GraphQL Blame 返回的每行作者和提交者也一致 | 单独核验平台账号映射，不能只看 Git 中的姓名 |
| PR #4 · 平台操作 | 仓库活动记录确认 Coder Bot 在 `66f9fec` 创建分支，随后推送 `82221f4`。同一 Bot 创建了 PR，CI 通过 | 独立核验实际操作者，不能只看提交者字段 |

PR #4 的两次提交均为 `unsigned`。本次仅验证了这组邮箱的账号关联。GitHub Verified 标记、强制签名要求、个人贡献图统计和 GitLab Push Rules 仍未验证。

### 权限边界

两个 App 均可读取元数据、Issue、Checks、提交状态和 Actions，可读写 Pull Request。Coder 拥有 `Contents: write`。Reviewer 仅有 `Contents: read`，Git 推送预检返回 403。实验无需管理权限或工作流文件编辑权限。

[合并接口](https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request) 同样接受 Contents 写权限。当前私有仓库套餐访问 [Rulesets](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets) 返回 403。仅允许人类合并的强制约束，以及 App 批准是否计入必需审批均未验证。还需单独验证受保护分支、组织安装、跨仓库复用和长时间 Agent 运行中的令牌续期。

## 5. GitLab 原生协作，Batonic 最小核验

### 自托管传输策略（已决定，分阶段实现）

代理后的实例可能公布容器名或内网 HTTP 地址。默认要求公布地址与可信远端一致。用户可显式接受来源差异，仍须验证项目路径与数字身份。该例外不授权明文传输。

HTTP 会暴露令牌和代码，且无法验证服务端身份。仅允许用户在注册时按项目明确选择并提示风险，不能根据私网 IP 自动启用。私有 CA 仅作用于指定项目的 REST、Git 和 glab，仍校验证书有效期与主机名或 IP。工具无法执行策略时停止并说明原因。使用模拟服务验证策略，真实实例的兼容性另行记录。

### 每人每项目两个 Bot

双机器人模式使用 [Project Access Token](https://docs.gitlab.com/user/project/settings/project_access_tokens/) 创建两个身份，显示名格式为 `{username} Batonic {role}`。用实际用户 ID 区分角色。同一账号的两个个人令牌无法提供这种身份分离。默认由人类合并。守护进程经显式授权提交时必须使用独立的 Merger 身份。

| 身份 | 建议起始角色与 Scope | 注册时应检查 |
|---|---|---|
| Coder | Developer，`api`、`write_repository` | 项目读取、开发分支推送、创建 MR 和回复讨论 |
| Reviewer | Developer，`api`、`read_repository` | 阅读代码、行级讨论、解决讨论与正式审批资格 |

该权限组合已在一个未启用 CI 的 CE 19.7 项目中验证。GitLab.com 的项目令牌受订阅等级限制，自托管实例还可能有组织策略。注册时应明确报告缺少的能力，不能静默回落到个人账号。轮换令牌后核对 Bot 身份。

[`api` Scope](https://docs.gitlab.com/security/tokens/access_token_scopes/) 授予较广的 API 权限。仅省略 Reviewer 的 Git 写 Scope 无法保证其不能通过 API 写代码。应结合[分支保护](https://docs.gitlab.com/user/project/repository/branches/protected/)、独立环境和原生 Agent 权限限制操作。目标分支不得允许 Coder 和 Reviewer 直接推送或合并。

显式授权的例外使用单独的 GitHub App（限定单仓库，仅读取元数据和 PR 用于核对结果，写入内容用于提交合并）或 GitLab Developer 项目机器人（仅 API 范围）。核实独立的数字 ID 和目标分支保护。拒绝直接推送权限、管理员权限和规则绕过。仅本地注册命令和守护进程可使用 Merger 凭据，不得将其放入 Agent 环境、提示、工作树或日志。禁止回退到个人账号、Coder 或 Reviewer。[GitHub 提交](https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request-asynchronously)和 [GitLab 合并列车请求](https://docs.gitlab.com/api/merge_trains/)均要求 SHA 匹配。

### Agent 用 glab，Daemon 用 REST

Agent 使用 [glab](https://docs.gitlab.com/cli/) 读取需求、创建 MR、[发表和回复行级评论](https://docs.gitlab.com/cli/mr/note/create/)、[查看 CI 日志](https://docs.gitlab.com/cli/ci/trace/)并[按 SHA 审批](https://docs.gitlab.com/cli/mr/approve/)。高级命令不足时可用 `glab api`。首版不要求所有 Agent 支持 MCP，也不自建一套评论和代码管理工具。

本机用 glab 1.141.0 对模拟 GitLab API 并发运行两个进程，通过独立的 `GITLAB_HOST`、`GITLAB_TOKEN` 和 `GLAB_CONFIG_DIR` 分别得到预期身份。[CE 19.7 验证](gitlab-validation.md)在未启用 CI 时确认了推送身份。各部署仍须核验权限与 Agent 环境。Daemon 直接查 REST，避免依赖 CLI 输出文案。

| 目的 | 核验依据与限制 |
|---|---|
| 任务路由 | 核对实例、项目、Owner ID、派单权限与标签。人类仍是 Assignee |
| MR 发现 | [Issue 的 closed_by](https://docs.gitlab.com/api/issues/#list-all-merge-requests-that-close-an-issue-on-merge) 与 [MR 的 closes_issues](https://docs.gitlab.com/api/merge_requests/#list-issues-that-close-on-merge) 表达关闭关联。普通引用只能辅助查找 |
| 返修信号 | [Discussion](https://docs.gitlab.com/api/discussions/) 记录具体问题。[Request Changes](https://docs.gitlab.com/user/project/merge_requests/reviews/#prevent-merge-when-you-request-changes) 受版本、权限和许可证影响，仅作增强 |
| 审查通过 | [审批 API](https://docs.gitlab.com/api/merge_request_approvals/) 支持批准时校验 SHA。整体 approved 可能在没有任何审批者时为真，旧批准也可能保留。须核对指定 Bot 与本轮版本 |
| 合并收尾 | [GitLab 自动关闭规则](https://docs.gitlab.com/user/project/issues/managing_issues/#closing-issues-automatically)依赖默认分支、配置与权限。分别核对 MR 和 Issue 的最终状态 |

## 6. 工作区与配置

[Git worktree](https://git-scm.com/docs/git-worktree) 允许在独立目录检出基线和被审提交。Batonic 负责准备和清理，Agent 根据项目约定决定开发分支和提交方式。worktree 共享部分 Git 元数据，不提供执行不可信代码所需的安全隔离。

项目注册写 SQLite。全局 YAML 管理用户偏好，本机项目 YAML 只保存允许的差异。**Prompt 只允许内置模板和用户全局定制**，同一开发者跨项目复用。团队研发规范继续留在原仓库。具体布局与字段见[架构设计](architecture.md)。

## 7. 实施与待验证事项

阶段顺序与验收条件见 [M0–M8 路线图](roadmap.md)。改派和重开规则见[轮询指南](polling.md)。

[服务模板](services.md)与[未签名快照](distribution.md)已有离线生命周期测试。[M8 清单](readiness.md)跟踪原生服务和凭据验证、两个平台的授权与 CI 等待窗口以及其余发布条件。[路线图](roadmap.md)中的 Windows 耗时仅来自一对作业。继续暂停真实 GitLab CI 验证。
