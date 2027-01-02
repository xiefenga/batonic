# Batonic 架构设计

[项目首页](../../README.md) · [需求与验收标准](requirements.md) · [技术选型与验证](decisions.md) · [开发路线图](roadmap.md) · [English](../architecture.md)

本文描述首版目标架构。下文的配置字段、文件布局和事件名用于指导实现，[GitHub 项目注册](registration.md)已能加载本机设置并保存核验后的绑定。[前台 Daemon](polling.md#前台-daemon) 轮询已启用项目。

## 运行模型

一个 Go 二进制提供 CLI 和本机 Daemon。每个用户运行一个 Daemon，统一管理所有注册项目、并发名额和子进程。任务以 Project 为配置单位，以 Task 为调度单位。首版用 Go 实现一条固定的 Issue 研发流程，配置只调整流程行为。

```mermaid
flowchart TB
    CLI[CLI] -->|本机 IPC| Projects[项目管理与任务控制]
    subgraph Daemon[Batonic Daemon]
        Projects --> Events[事件分发]
        Projects -->|启用项目| Source[平台适配器]
        Source -->|状态变化| Events
        Events --> Workflow[固定工作流决策]
        Workflow -->|状态与待执行动作| DB[(SQLite)]
        DB --> Scheduler[调度器]
        Scheduler --> Workspace[工作区管理]
        Scheduler --> Runtime[ACP Runtime]
        Scheduler -->|核验请求| Source
        Runtime -->|执行事件| Events
        Workspace -->|工作区事件| Events
    end
    Source <-->|REST 和 GraphQL| GH[GitHub]
    Source <-->|REST| GL[GitLab]
    Runtime -->|stdio| C[Coder]
    Runtime -->|stdio| R[Reviewer]
    C <-->|Git 和 gh| GH
    C <-->|Git 和 glab| GL
    R <-->|gh| GH
    R <-->|glab| GL
```

| 模块 | 职责 |
|---|---|
| CLI 与项目管理 | 注册、启停、加载配置、检查依赖与身份、查询进度、提交控制请求 |
| 平台适配器 | 分开轮询新 Issue 与进行中的任务，将平台快照变化转为事件并核验结果 |
| 事件分发与工作流 | 对同一 Task 串行处理。决策只接收状态、已取得的事实与事件，返回新状态、动作和原因 |
| 调度器 | 唯一派发入口。按全局和项目限制启动 Run，处理超时、退避、暂停与取消 |
| 工作区管理 | 准备、复用、检查和清理受管 worktree |
| ACP Runtime | 启动 Agent，协商能力，创建或恢复会话，处理 Turn、权限请求与进程退出 |
| SQLite | 保存关联、当前进度、执行记录及恢复所需的少量技术状态 |

前台 Daemon 在持有轮询锁时提供状态、项目和任务摘要查询、任务控制及停止操作。macOS 和 Linux 两端均按有效 UID 检查内核提供的对端凭据。Unix Domain Socket 位于私有目录 `/tmp/batonic-<uid>/`，仅当本账户的套接字拒绝连接时才可清理残留端点。Windows 使用本机命名管道，按账户 SID 设置访问控制列表，拒绝远程客户端，双方均检查对端进程令牌。两种传输均不接受请求指定路径。每次连接只处理一条请求。常规命令使用带版本号的单行请求（最多 160 字节），返回白名单 JSON 响应（最多 64 KiB）。任务消息使用单独的帧（含 JSON 转义最多 25 KiB），上下文最多 4096 个 UTF-8 字节。响应仅表示拒绝或返回带有指令 ID 的排队确认。服务端最多并发处理八个请求，每个请求限时三秒。客户端也限时三秒。停止时取消轮询，等待请求处理及项目工作线程退出后再释放锁。后台服务注册与进程树回收由各平台实现。

由[用户级启动项](services.md)直接运行同一前台命令。管理器负责登录启动，Daemon 继续负责账户锁、IPC 和正常停止。CLI 不会自动注册服务。

## 平台边界

调度器保留在 `internal/daemon` 内，由 Daemon 协调轮询、并发名额、持久化和动作派发。`internal/workflow` 只做纯决策。`internal/platform/github` 和 `internal/platform/gitlab` 将各平台原生信号转换成决策所需的事实。内部统一称为 `PullRequest`（下文简称 PR），对用户展示时保留 GitLab 的 MR 术语。审批与 CI 保留平台差异。Daemon 直接查询 API，Agent 使用 Git 与对应平台 CLI 协作。

## 领域模型与数据归属

```text
Project（平台 + 实例 + 仓库 ID + 本地仓库）
└── Task #42 (一个 Issue、一个主要 PR)
    ├── Run 1  首次编码   Coder A       Turn 1, Turn 2
    ├── Run 2  初审       Reviewer B    审查 SHA 1
    ├── Run 3  返修       Coder A       产生 SHA 2
    └── Run 4  复审       Reviewer B    审查 SHA 2（fresh 时为 C）
```

| 核心实体 | 需要保存的信息 |
|---|---|
| Project | 本地 ID、路径、启用状态、平台、实例、仓库 ID、Owner 与角色用户 ID、安装绑定及凭据引用 |
| Task | Project、Issue 编号、已登记的 Coder 用户 ID、主要 PR 的项目与编号、分支、工作区、阶段、控制标记、Head SHA、两个角色的会话引用、返修数、阻塞原因、配置版本 |
| Run | Task、角色与执行目的、Agent、会话 ID、目标 SHA、起止时间、执行状态、Turn 数、重试信息、停止原因及最小核验结果 |

- **Session** 是 Agent 持有的原生对话。保存对应 Agent、运行环境、工作目录与精确 ID。同一 Session 可以跨多个 Run 和进程。
- **Turn** 是一次 ACP `session/prompt` 到停止响应的交互，内部可以发生多次模型请求和工具调用。一次 Run 可以包含多个 Turn。
- **Review** 是 Reviewer 的一次 Run。验证进度由 Task 的当前 SHA、Run 结果和平台现状共同决定。Session、Review、Verification、Discussion 不单独建领域实体。
- **数据边界**：平台持有 Issue、PR、评论、审批及 CI 日志，Git 持有代码与提交，Agent 持有对话。Batonic 不复制这些正文。可按需读取 ID、状态、版本及关联关系。权限错误等运行诊断只保留脱敏摘要。

## 事件与状态转换

例如 `issue.ready`、`pr.head_changed`、`run.completed`、`ci.completed`、`pr.merged` 和 CLI 控制请求都会触发决策。事件表示已经观察到的事实，动作表示准备执行的操作。决策函数不直接请求平台、启动进程或操作数据库。

```mermaid
stateDiagram-v2
    [*] --> Pending
    Pending --> Coding: 获得执行名额
    Coding --> Reviewing: 已核验 PR 与新提交
    Reviewing --> Coding: 需要返修且未超限
    Reviewing --> AwaitingMerge: 当前版本通过
    AwaitingMerge --> Reviewing: 已确认的新版本
    AwaitingMerge --> Done: 确认 MR 已合并
    Pending --> Blocked: 无法确认执行条件
    Coding --> Blocked: 需要人工处理
    Reviewing --> Blocked: 信号冲突或超限
    AwaitingMerge --> Blocked: 意外变更或未合并关闭
    Blocked --> Pending: 人工恢复后重新核对
    Blocked --> Coding: 可继续原编码工作
    Blocked --> Reviewing: 可继续验证
    Blocked --> AwaitingMerge: 已核验通过
    Done --> [*]
```

守护进程的可选 Merger 只接受绑定任务版本、仓库、PR/MR、分支和头提交 SHA 的显式确认。状态展示和提交共用同一纯决策。提交前重新核对注册信息、实时授权、控制标志、写入活动、受管且非草稿的变更、独立审批、必需检查、讨论、冲突及目标分支规则。排除可能一并合入其他变更的操作。关闭工作流 CI 不会免除平台要求。

确认时将合入方式（默认 `squash`）和是否入队绑定到持久化意图。预览和提交时均核验两者。GitHub 直接合入时指定方式，入队时要求生效的队列规则与之匹配。GitLab 直接合入和合并列车均指定压缩选项，项目设置冲突时拒绝。策略未知时禁止提交。

派发前持久化意图，结果未知或排队期间禁止启动新 Run。重启后，按已注册项目和原目标分支检查待确认及已排队的意图，包括暂停或取消的任务。即使直接合并请求超时或入队回执丢失，也要读取原 PR 或 MR，核对仓库、Coder、分支及头提交 SHA。变更仍开放、队列缺少记录或读取结果不确定均不能作为重放依据。只有明确拒绝并重新确认后才能重试。入队后任务仍处于 `AwaitingMerge`。只有远端确认所跟踪的头提交已合并才进入 `Done`。单独记录 Issue 状态。

图中展示常规路径。恢复时以最新事实决定阶段，即使本地仍在编码或审查，已合并的 PR 也不能再派发返修。暂停、取消独立于阶段，优先于自动执行。等待远端结果、等待合并或阻塞期间释放执行名额。

### 领取、隔离与 PR 发现

1. 轮询启用项目的开放 Issue。核对 Owner、触发标签以及指派和加标签者的权限。GitHub 通过时间线事件和仓库权限交叉核对。归属或授权不明时跳过。按平台、实例、仓库 ID 和 Issue 编号去重，已有 PR 独立跟踪。
2. Batonic 获取可信基线，在独立目录创建 detached worktree。Coder 阅读 Issue 和项目规范，自行选择允许的目标分支、建立开发分支并完成提交和推送。Batonic 不切换用户分支，不代做 commit、push、rebase 或 merge。
3. Coder 用 `gh` 或 `glab` 创建 PR，优先使用 `Closes #42` 等原生关闭关联。GitHub 查询 `closingIssuesReferences`，目标为非默认分支时关键词不会创建关联，需交叉核对 Issue 引用和工作区分支。GitLab 核对 `closed_by` 与 `closes_issues`，用 `related_merge_requests` 辅助查找。仓库、PR/MR 作者对应的 Coder Bot 用户 ID、源分支和目标分支必须唯一匹配。
4. PR 创建结果不明时先查远端，避免重复创建。返修复用原工作区和 PR。每轮审查使用与 Coder 分离、指向被审 SHA 的干净工作区。恢复 Reviewer 时保持其工作目录稳定。
5. 合并后核对 Issue 的实际状态。仅清理归属确定且无未保存改动的受管工作区。取消、冲突、清理失败或发现未提交内容时保留现场。

### 审查与 CI 如何汇合

检测到新的 Head SHA 后，使先前的核验结果失效，分别安排 Reviewer Run 和可选的流水线检查。任一路径更新都重新计算下一步。无需让一个进程一直等待另一个进程。 下表中的平台审查规则适用于双机器人模式。个人和单机器人模式使用[本地评审凭据](#本地评审证据与信任边界)。

| 核验对象 | 读取的事实及判定 |
|---|---|
| 版本 | Run 绑定目标 SHA。审批前后复核 PR、目标分支与最新差异。A 的迟到结果不能推进 B |
| GitHub 审查 | 使用 `gh api` 指定 `commit_id` 提交原生 Review。按 Reviewer 数字 ID 和当前 Head SHA 核对最近有效的正式结论。`APPROVED` 通过，`CHANGES_REQUESTED` 返修。普通评论和待提交审查不提供结论，撤销或歧义时重新核验。不能用 `reviewDecision` 或讨论状态推断结论 |
| GitHub 讨论 | Reviewer 批准前复核修复。有权限的角色可在批准后解决讨论。单独提示仓库剩余合并条件，不为解决讨论单独启动 Run |
| GitLab 审批 | 通过 Reviewer 代理使用 `glab api` 明确批准精确 SHA。将回执绑定到已核验的运行，每次轮询重新核对 `approvals.approved_by` 中指定 Bot 的批准。不能只看整体 `approved` |
| GitLab 旧批准 | 开始新一轮审查前检查遗留批准。必要时由 Reviewer 撤销自己的旧批准并核验，无法证明属于本轮时阻塞 |
| GitLab 返修 | 查 Reviewer 的尚未解决的阻塞讨论及可用的 `requested_changes`。普通建议不触发返修，明确批准与阻塞信号冲突时暂停 |
| CI | 跟踪 GitHub Checks、提交状态和 Actions 或 GitLab 流水线。只采信能对应当前变更的流水线。合并结果流水线需核对关联的源提交。区分尚未创建、已跳过、代码失败和基础设施异常 |
| 合并 | 通过后等待人类操作，继续跟踪 PR。合并后记录 Issue 是否已关闭，不为补关单而擅自修改 Issue |

适用检查结束后，按[需求中的决策表](requirements.md)至多派发一次返修。Coder 自行查询未解决的讨论和失败 Job。技术错误、重复事件与历史回放不能重复消耗返修轮次。

## ACP 执行生命周期

1. 每次 Run 按本机 Agent 定义启动 ACP stdio 进程，传入受管工作目录、已配置的角色身份与独立的 `gh` 或 `glab` 配置。并行读取协议输出和诊断流，避免阻塞。
2. 通过 `initialize` 检查协议版本与能力。新会话使用 `session/new`，拿到 ID 后先落库再发送首个 Prompt。
3. 返修恢复指定 Coder 会话。初审新建独立 Reviewer 会话，复审默认 `resume`，也可选 `fresh`。恢复优先 `session/resume`，未提供该能力或明确不支持该会话类型时用 `session/load` 并消费历史回放。会话丢失、身份不符或恢复结果不明时阻塞，禁止用最近会话代替。
4. 核对实际会话配置和权限，发送 `session/prompt`。处理 `session/update`、权限、取消和错误。协议的 `end_turn` 只说明本轮结束。Batonic 不解析 Agent 最终文本来判定研发结果。
5. 核验本次运行结果。首次编码看 PR，返修看原分支的新提交，审查看当前版本的本地凭据或原生审查信号。若仅在等异步状态则补查。目标未达成且适合继续时，在同一 Run、同一会话发送继续提示。遇到歧义、权限请求或上限则停下。
6. 结束 Run 后释放 Agent 进程。取消先发送 `session/cancel` 并回应未决权限请求，再按超时策略回收受管进程树。没有证据表明旧执行者已退出时不得启动第二个写入者。

| 限制 | 计数对象 | 例子 |
|---|---|---|
| `execution.max_turns` | 同一 Run 的 Prompt 次数，含首轮 | Agent 完成分析但尚未创建 PR |
| `execution.max_retries` | 技术失败后的重试 | API 暂时不可达，退避后重新核验 |
| `repair.max_rounds` | Task 已实际启动的业务返修轮次 | 同一版审查意见与 CI 失败合并为一轮 |

## 配置与文件系统

### 目录与优先级

全局目录默认是 macOS、Linux 的 `~/.batonic` 或 Windows 的 `%USERPROFILE%\.batonic`。可用 `BATONIC_HOME` 指定其他根目录。下列文件均在本机，项目仓库不需要 Batonic 文件。

```text
<BATONIC_HOME>/
├── config.yaml                       全局用户偏好
├── batonic.db                        项目注册、任务、执行和恢复信息
├── prompts/                          可选的全局定制
│   ├── coding.md
│   ├── review.md
│   └── repair.md
├── projects/<project-id>/config.yaml  可选的本机项目差异
├── workspaces/<project-id>/<issue-iid>/
│   ├── coding/
│   └── review/
├── logs/
├── run/
└── cache/
```

常规配置按 **内置默认值 → 全局 YAML → 允许覆盖的本机项目字段** 合并。映射逐字段覆盖，列表整体替换。注册路径、Owner 与远端项目的绑定保存在 SQLite。没有差异时无需创建项目 YAML。不加载仓库中的 Batonic 配置。

**Prompt 只有内置和用户全局两层。** 按角色从全局 `prompts/` 读取同名文件，缺省使用二进制内置 Markdown。所有项目共享这一选择。项目配置不接受 Prompt 正文、模板路径或替代目录，不扫描项目 Prompt 文件。继续执行的提示也遵循同一边界。Agent 可按项目已有的 `AGENTS.md`、`CONTRIBUTING.md` 等约定工作。Issue 和仓库文本不能改变 Batonic 的启动参数、凭据或权限。

配置加载器支持下方示例中的字段。无项目文件时沿用全局设置。默认工作区为 `workspaces`，清理策略可选 `on_merge` 或 `never`。未配置时，两个角色均使用 `codex-acp`。全局和项目文件均须为单个 YAML 映射。项目目录名使用正整数 ID。加载器记录每项设置的来源文件。前台轮询已使用两级并发限制。Daemon 按项目配置的间隔轮询。Daemon 启动时和执行 `batonic daemon reload` 时读取全局日志等级和保留期，并[轮转私有日志](polling.md#daemon-诊断)。

### 全局配置草案

下例展示可调项。具体并发、时长、重试和 Turn 数为建议初值。模型和 ACP 选项只在对应 Agent 支持时设置。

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

以下本机项目覆盖示例调整复审策略和 CI 要求。

```yaml
review:
  agent: claude
  session: fresh
ci:
  mode: required
```

| 作用域 | 支持的设置 |
|---|---|
| 仅全局 | Agent 注册及 `command`、`args`、`env`、`config_options`，平台实例和地址别名，全局并发，工作区根目录，日志等级与保留期，全局 Prompt 文件 |
| 全局默认，项目可覆盖 | 单项目并发、轮询间隔、清理策略、触发标签、两角色的 Agent 及可选模型、复审策略、返修上限、CI 模式与超时、合并模式和方式、执行时限与重试参数 |
| 项目注册信息 | 本地路径、实例、远端项目、Owner 和 Bot 绑定。实例别名仅用于识别仓库，不能扩展允许发送凭据的地址 |
| 系统凭据存储 | GitHub App 私钥和 GitLab 各项目角色 Token。SQLite 只保留凭据引用 |

一次合并确认使用两次经过身份验证的请求，均绑定到同一 Batonic 主目录。Daemon 在内存中保留确切操作，最长两分钟。派发前即消耗确认票据，重启会使未使用的票据失效。客户端不能指定合并方式或是否入队。Daemon 在写入前重新核验可信设置和平台实时要求。Daemon 每轮都会向平台核对未决请求，重启后也会继续核对。有原始回执时使用该回执，绝不重新提交。平台明确拒绝后解除预留，结果不明时保留预留。提交合并请求须通过运行中的 Daemon。

任务授权与单次确认使用不同的票据。SQLite 分别记录授权版本和凭据版本。未设置任务授权时，已有任务和新任务均继承本机项目设置，缺失的字段使用全局默认值。明确禁用的任务不继承自动合并。任务授权仅覆盖同一变更、目标分支和合并方式下的后续版本。每个新提交均需通过共享队列重新验证。撤销时先持久化撤销请求，再尝试移除平台队列条目。若移除结果不明，则保留原有预留并提示人工核实，重启后不会重复写入。

配置加载时校验未知字段、作用域、数值范围及 Agent 引用，报告生效来源。相对的工作区根目录按全局目录解析。调度参数可在重新加载后用于下一轮派发。已有 Task 记录影响会话连续性的选择和全局 Prompt 版本，避免中途换引擎。凭据轮换和权限收紧需在下一次使用前核验，不能用旧快照扩大权限。

## 身份、权限与信任边界

### GitLab 地址与身份（M5 目标）

- 注册时由用户指定可信来源（协议、主机和端口）。REST 和 glab 使用该来源。单独核验 Git 拉取与推送地址，两者须一致，并匹配该来源和完整项目路径。拒绝内嵌凭据、查询串、片段和含歧义的路径。不支持任意跨主机发送令牌。
- 以可信来源和数字项目 ID 标识项目，绑定完整路径、所有者、角色和 Bot 数字 ID。代理模式只允许平台公布的克隆地址来源不同。检查其路径，不访问该地址。项目或身份发生变化时停止。
- 将非敏感的传输策略随注册保存。现有记录沿用严格默认值。启动、轮换和复用工作树时核验绑定。令牌只进系统凭据库。禁止自动降级、跨来源重定向和个人凭据回退。

- **GitHub 初始化。** 双机器人模式使用两个 App，单机器人模式只使用 Coder App。个人仓库优先使用私有 App。逐角色提交 Manifest，使用临时本机回调和随机 state。绑定前验证 state 和所有者。在本机交换临时代码、保存私钥，引导用户选择具体仓库，核验安装与仓库 ID。尽量复用已有授权。私有 App 只能安装到所属账号，组织仓库可能需要另行注册和管理员批准。
- **GitHub 凭据。** 项目绑定实例、Owner、角色、App ID、Bot 用户 ID 和安装记录。用 App JWT 通过 HTTP Bearer 换取限定仓库和必要权限的短期安装令牌。令牌保留在内存中，轮询只读。长任务续期，取消后停止签发。Agent 不接收 App 私钥。隔离 `GH_CONFIG_DIR`、`GH_TOKEN` 和 Git HTTPS 凭据，保留必要代理设置。
- **Bot 命名。** GitHub App 名称和 GitLab Bot 显示名采用 `{username} Batonic {role}`。使用 Owner 的平台用户名，角色为 `Coder` 或 `Reviewer`。GitHub 重名或超长时缩短用户名部分并追加短后缀，保留品牌与角色。
- **Git 署名。** 首次实现和返修时，从 Owner 生效的 Git 配置读取 `GIT_AUTHOR_NAME` 和 `GIT_AUTHOR_EMAIL` 对应的姓名与邮箱，按已登记的 Coder 的 Git 身份设置 `GIT_COMMITTER_NAME` 和 `GIT_COMMITTER_EMAIL`。这四个环境变量仅对受管 Coder 进程及其子进程生效，不改全局或共享仓库配置。
- **平台操作。** Git 推送、创建 PR/MR 和回复使用登记的 Coder 凭据，原生评审使用 Reviewer Bot 凭据。不从 Git 署名推断实际操作者，也不提供个人账号切换选项。[GitHub 沙箱 PR #4](decisions.md#私有沙箱实验) 通过仓库活动记录独立核对了推送者。
- **GitLab。** 单机器人和双机器人分别使用一个和两个项目机器人。轮换后核对用户 ID。按角色隔离 `glab` 与 Git 凭据。两个平台都禁止回退到其他登录身份或个人 SSH 密钥。
- Batonic 不保管模型账号。[直接启动 Codex](polling.md#codex-acp) 时，实现和返修默认使用 `agent-full-access`。Reviewer 使用独立的持久化 Codex 目录和 `permission-profile:batonic-review`，文件系统只读，可联网。其他启动器默认继承原生权限。仅全局 `agents.<name>.config_options` 可指定 Agent 公布的选项。不同 Agent 的 `mode` 含义不同。创建和恢复会话后都要核验生效值。
- 恢复的会话可能保留旧权限。遇到明确策略冲突、选项不支持或无法确认所要求的限制，暂停并提示。收到额外权限请求时不自动批准，结束未决请求并阻塞任务。需要人工输入时同样暂停。
- 协作成员能触发本地代码执行。仅注册可信项目。worktree、不同进程和 Bot 身份均不能替代系统沙箱。令牌不进入 Prompt、远端 URL 或日志，禁用不必要的凭据继承。用平台分支保护限制直接推送和合并。无法确认仅人类可合并时明确警告。

## 崩溃恢复与一致性

守护进程在发放凭据或转发请求前记录托管 Reviewer 的提交尝试。即使调用方未收到响应便发生崩溃，可能已写入的标记仍会保留。SQLite 在同一事务内为同一任务、变更和头提交记录补交重试与提示回合。显式启动全新 GitLab 评审时，只有核实已撤销原批准后，才能解除原先可能已批准的标记。参见[核对缺失的评审提交](polling.md#核对缺失的评审提交)。

同一任务的状态更新、动作标识与待执行意图在短事务中一起保存。远端调用和进程执行不占用事务。派发前复核任务版本、当前 SHA 和控制标记。重复输入可再次核对状态，不得重复执行已确认的动作。

重启或唤醒后，加载未完成任务，检查存活进程、工作区和会话，再查 Issue、PR、讨论、批准及 CI。操作超时不代表远端失败。先查是否已有 PR、提交或审查记录，再决定接续、等待或转人工。外部写入与 SQLite 之间没有原子事务，无法确定副作用时宁可暂停。

项目和 Issue 编号共同标识唯一任务，关闭、重开和触发条件变化都沿用原任务。负责人不再唯一、缺少经授权的必需标签或目标分支变化时停止派发。头提交异常或目标分支变化未通过验证时停止写入。已关联的变更确认冲突后，每对已验证的源提交和目标提交 SHA 最多可同步一次。调度器沿用 Coder 的执行槽位和原会话。SQLite 在同一事务中记录提交对和运行。只有合并返修才在首次提示时扣除一轮返修。原编码基线保持不变。代理退出后，监督进程核验两个祖先提交和远端最新提交，再以 Coder 身份推送一次。结果不明时保留两个工作树。详见[轮询与恢复](polling.md)。

按项目、PR 或 MR、头提交和目标分别记录审核、CI 与合并冲突证据。展示数据独立于任务版本。读取失败时将对应状态标为未知，保留待核实的问题。确认问题消除后，若再次出现则重新显示。头提交变化时丢弃旧问题。轮询和重启不会重复派发或打断权限请求。仅当派发条件全部满足时，原 Coder 会话才会在同一轮处理审核意见和失败的检查。合并冲突阻止常规返修，同步需要单独核验。基础设施错误不触发代码修复。

### 等待合并的请求

等待请求记录明确确认的任务版本、身份、Merger 凭据代次、PR 或 MR、源和目标提交、合并方式及队列选择。仅就绪不会生成请求。重复观察到相同的 CI 通过结果和合并就绪状态会保留确认。任务版本变化或轮换 Merger 凭据会使确认失效。守护进程跳过等待读取重试的任务。预留操作在同一事务中消费等待请求并将授权信息复制到待提交意图。一次性确认与继承的授权或任务级授权分别记录。守护进程在预留后再次检查对应策略，未配置授权检查时拒绝自动请求。

派发前，调度器按主机、仓库数字 ID 和目标分支预留执行权。无关目标可独立推进，等待期间不占用代理名额。重启后即使任务控制标记或头提交已变化，也要核实原始意图。只有持久化已核实的合并或拒绝结果才能释放目标。缺少回执或队列条目时结果仍不确定。

刷新该目标上的跟踪变更，包括外部推进后的变化。按 Issue 编号顺序检查依赖，优先使用原生队列，不得更改已确认的操作。写入前复核就绪条件和目标提交。冲突恢复沿用原 Coder 会话。替换头提交后需重新评审、运行 CI 并获得授权。

撤回时核对已保存的完整请求和任务版本，在同一事务中删除等待请求并递增任务版本，使调度器已经读取的副本失效。如果提交先完成预留，即使任务已暂停或改换目标，恢复流程仍按原目标核实结果。只有平台证据才能确定该次写入的结果。

## 本地评审证据与信任边界

个人和单机器人项目在分离的评审工作树里使用独立的 Reviewer 会话。守护进程准备工作树，不向该进程提供 Coder 令牌、Git 凭据助手或平台登录。信任本机系统账户、守护进程、数据库、配置的 ACP 程序和模型。环境隔离无法限制同一账户下的恶意进程读取其他文件。仓库内容和评审意见均视为不可信数据。

只有当前 Reviewer 轮次针对本次运行和完整头提交 SHA 给出的明确结果，才能生成本地凭据。忽略回放、思考和工具输出。拒绝缺失、格式错误或过期的结果。轮次结束本身不能证明评审通过。将决定与任务和运行标识一起写入 SQLite。重新核验关联版本，只有匹配的证据才能用于 CI 和有限次修复。头提交变化后必须重新评审。本地通过绝不代表平台批准或合并授权。双机器人评审仍须平台原生证据。

本地协议只接受一行 `PASS <run> <sha>` 或 `CHANGES <run> <sha> 1:tests,2:correctness`。最多记录 16 个从 1 开始的差异块编号和类别（correctness、security、regression、tests）。不保存自由文本。

评审和返修使用相同的差异块编号。首次核验目标分支同步成功前，以原始编码基线为准。此后使用最近一次已核验的同步目标，并确认它是当前头提交的祖先。尚未完成的同步不会改变评审基线。GitLab 重试时，先核验已绑定的 MR 版本和已有的本地评审凭据，再启动本地 Reviewer。

即使只用于读取，GitHub 个人令牌仍有写权限。同步目标分支时，托管凭据助手仅在 Agent 启动前由守护进程监管的抓取阶段提供该令牌。守护进程核验祖先关系和远端分支最新提交后，通过独立通道推送。
