# 轮询 GitHub 和 GitLab 项目

[项目注册](registration.md) · [路线图](roadmap.md) · [English](../polling.md)

仅对已注册的可信工作目录运行此命令。它能以代理的权限执行本地工具、推送分支、创建 PR 或 MR、提交评审和推送返修。工作树不提供操作系统级沙箱。请单独核实目标分支保护及仅允许人类合并的限制。升级前请备份已有数据库。迁移保留注册信息和任务。旧版程序无法打开版本 11 的数据库。

```sh
batonic project poll ./checkout --issue 42
```

省略 `--issue 42` 可检查跟踪中的 PR 或 MR 并扫描所有打开的 Issue。注册本身不会启用轮询。前台进程按发现顺序输出任务状态和跳过原因后退出。任务受阻时返回非零退出码。

## 前台 Daemon

新注册项目和从旧版本升级的项目默认都不启用。逐一核实可信工作目录后，启用需要轮询的项目。启动 Daemon 至少需要一个已启用项目。

```sh
batonic project enable ./checkout
batonic daemon
```

Batonic 启动时读取已启用项目的根目录和全局并发上限。每个项目每轮都会检查注册绑定、Git 身份、远端和配置。第一轮立即开始，每轮结束后等待 `scheduler.poll_interval`（默认 `30s`，可按项目覆盖）。失败后等待时间逐次翻倍，最多为轮询间隔的 16 倍，成功后恢复。其他项目独立运行。

按 Ctrl+C 取消工作并等待所有执行进程退出。macOS 和 Linux 也可发送 SIGTERM。请先停止轮询，再运行 `batonic project disable ./checkout`、启用其他项目、更改全局并发上限或手动轮询和恢复运行。进程退出时系统会释放账户锁。更改 `HOME`、`USERPROFILE`、临时目录或 `BATONIC_HOME` 也无法启动第二个轮询进程。

在 macOS 和 Linux 上，Batonic 根据有效用户 ID 锁定 `/tmp/batonic-<uid>.lock`。轮询期间请保留该文件。Windows 使用按账户 SID 命名的全局互斥量，覆盖该账户的所有登录会话。手动轮询可用于未启用的项目，不改变启用状态。

轮询期间可运行 `batonic status`。诊断信息写入标准错误。出现 `daemon.poll_failed` 时，按项目 ID 检查配置、工作目录、凭据和网络。出现 `daemon.task_blocked` 时，先查看任务状态再重试。Daemon 仅在前台运行。系统服务注册仍待实现。

### 崩溃或唤醒后

运行普通轮询或启动前台 Daemon。每轮都会检查已领取的任务和执行记录，即使对应的 Issue 已从触发列表消失。已领取但尚无执行记录的任务重新通过授权检查后可启动一次。对于中断的执行，Batonic 会核对原角色、会话、托管路径、提交和工作树是否干净，并独立复查目标分支、关联的 PR 或 MR、评审、CI 和合并状态。仅确认推送时任务仍会阻塞。确认返修结果后保留原有返修轮数。

只有原进程监管方能记录进程树已退出。在 macOS、Linux 和 Windows 上，缺少退出记录时（包括旧版本中尚未结束的执行），任务会以 `termination_unconfirmed` 阻塞。Batonic 重启后不会向保存的 PID 发送信号。轮询会继续核对远端事实，可在保留工作树的同时报告合并结果。人工干预前请检查原进程和工作树。启动重试无法解除此阻塞。

GitHub 要求已注册的 Reviewer 对当前头提交给出正式结论。GitLab 还需要与该 Reviewer、MR、执行和头提交匹配的已存回执才能确认批准。仅有保留的批准无法推进任务。写入结果不明时，请再次轮询以检查迟到的证据。恢复过程不会重复发送提示词或再次创建 PR 或 MR。

### GitHub 目标分支前进时

Batonic 保留原始编码基线和工作树。对于打开的 PR，GitHub 必须确认可合并。同一目标分支前进时，Batonic 会从上次验证的分支顶端核对提交祖先关系，并核实 PR 记录的基线、Issue 关联、授权、仓库、Coder、分支和确切的头提交。每次继续前进都必须基于上次验证的顶端。评审和 CI 仍以 PR 当前头提交为准。仅目标分支前进不会消耗返修轮数，也不会触发变基、推送或合并。

如果打开的 GitHub PR 在任一页返回的可合并状态为 `UNKNOWN`，Batonic 会丢弃本次读取的部分结果，按有上限的退避策略从第一页重新读取。如果跟踪轮询用尽重试次数，下一轮可以从已保存的阶段继续，无需重复评审。冲突和证据缺失仍会阻止任务推进。

在评审或返修提示执行期间，托管的 Git 和 GitHub CLI 辅助程序会在发放凭据前重新核对当前任务、授权、关联的 PR、头提交和目标分支，使用同一令牌的读取命令也要经过检查。返修推送后，只有确认远端头提交与干净的本地工作树中的后继提交一致，才能回复。发放凭据后到 GitHub 处理请求前，远端状态仍可能发生变化。

对于类似 #113 的任务，请先停止前台 Daemon，将路径替换为已注册的工作目录。运行以下命令一次以恢复观察，再运行一次以在重新核实后启动首次评审。

```sh
batonic project poll ./checkout --issue 113
```

仅当 GitHub 任务在首次评审前因 `uncertain` 阻塞、实现已验证、Coder 已确认退出、会话匹配、工作树干净、目标分支前进已核实，且没有结果待确认的写操作或已有评审结论时，才能恢复。恢复这一轮返回 `Reviewing`，不会启动代理。若任务仍受阻，请先检查相关证据再人工干预。此命令不会清除其他阻塞或重新执行 Coder。

### 在线控制 Daemon

使用同一操作系统账户，在另一个终端查询正在运行的 Daemon。最后一条命令会停止**所有已启用项目**的轮询，请在准备好时再执行。

```sh
batonic daemon status
batonic daemon projects
batonic daemon tasks
batonic daemon stop
```

状态命令显示启动时已启用的项目数。项目列表按 ID 显示已注册项目的平台和启用状态。任务列表按任务 ID 降序显示记录的阶段和标志。每个列表最多返回 256 行，超出时会提示。收到在线响应表明 Daemon 可用，单个代理进程可能已经退出。无法验证响应时命令会失败。即使 Daemon 已停止，也可用 `batonic status --once [--all] [--issue N]` 读取本机数据库快照。

端点由操作系统账户决定。更改 `BATONIC_HOME` 会改变快照来源，无法选择另一个 Daemon。停止命令确认已收到关闭请求。请等待前台进程回收所有工作线程并退出，再启用或禁用项目。重新启动 `batonic daemon` 使变更生效。响应超时时，请先检查前台进程再重试。

### 控制单个任务

在只读仪表盘的任务列表中按 Enter，或运行 `batonic status --once --issue 42` 查看快照。两处都会显示当前可用的控制命令。请在另一终端执行命令。

核对仓库并复制最新的 `Control key`（项目 ID、议题编号、任务 ID、版本）。每次操作前都要重新读取，以下数字仅为示例。停止轮询后直接执行命令。前台 Daemon 运行时，在同一系统账户和同一 `BATONIC_HOME` 下加上 `--live`，也可从 `batonic daemon tasks` 获取键。

```sh
batonic status --once --issue 42
batonic task pause 1.42.7.12
batonic task resume 1.42.7.13
batonic task cancel 1.42.7.14 --live
```

暂停和取消会持久化，停用项目后仍可执行。队列中的任务会移除。运行中的任务会收到停止请求，只有确认进程树退出后才释放写入者。命令成功表示已记录请求。请重新查看状态，尤其是在响应超时后。出现 `termination_unconfirmed` 时，先人工检查原进程和工作树。取消永久生效，保留分支和未提交的编辑。已完成或取消的任务拒绝后续操作。

如果在 Batonic 预留首次编码运行之后、启动 Coder 之前暂停，调度方可以结束未使用的预留。恢复后，请用 `batonic status --issue 42` 查看显式重试命令 `--retry-coding`。这也适用于在验证身份期间、启动获取进程前，或成功获取基线后核验基线和编码目录或交由 ACP 启动时暂停的情况。基线不匹配仍会阻塞编码。如果获取基线的进程树可能仍在运行，写入者会继续保留。提示次数为零本身无法证明进程未启动。

如果调度方确认常规评审或返修从未启动且未尝试远端写入，它会结束未使用的预留，任务保持暂停并回到 `Reviewing`。恢复后的下一轮轮询会重新核对当前提交、评审和 CI。只有 Coder 预留提示时才会消耗返修轮次。

如果进程已经启动，在 ACP 初始化、创建新会话或恢复已有会话期间暂停时，Batonic 会等待监管方确认清理完成。恢复后，请使用 `batonic status --issue 42` 显示的启动重试命令。无法确认进程退出时，仍会保留写入者。

Batonic 同时保存启动阶段和退出凭证，即使在结束运行前崩溃，仍可按相同方式重试。如果控制操作中断了已恢复会话的保存，重试时必须重新打开原会话。GitHub Reviewer 在交由 ACP 启动前可以安全停止。对于 GitLab，只有评审准备始终为只读操作时才同样适用。如果可能已经开始撤回批准，恢复前请先核对远端结果。

恢复需要项目已启用，并会联网检查注册、议题授权和已有版本的目标分支、基线、头提交及会话绑定。恢复只解除暂停。轮询时仍需检查平台证据，发送提示前仍需验证会话和权限。安全阻塞不会消失。若运行中断，请检查远端写入和本地修改，再按下文的专用恢复步骤操作。

对于已关联的 GitHub PR，恢复时会核对议题关联和头提交，只有经过验证的目标分支快进才会被接受，编码基线保持不变。首次编码和 GitLab MR 仍要求目标分支指向原基线。

### Daemon 诊断

`batonic daemon` 将可读事件写入标准错误，并将私有 JSON Lines 文件写入 `$BATONIC_HOME/logs/`（默认 `~/.batonic/logs/`）。标准输出保留给命令结果。仅 Daemon 写日志文件。重启后，全局 `config.yaml` 中的配置对两种输出同时生效。

```yaml
logging:
  level: info
  retention: 7d
```

可选级别为 `debug`、`info`、`warn` 和 `error`。INFO 包含 `daemon.started` 和 `daemon.stopped`。DEBUG 增加带数字项目 ID 的 `daemon.poll_started`。即使在 DEBUG 级别，事件也不包含原始错误、路径、凭据、Issue 正文、提示词或会话详情。

每次启动都会新建 `daemon-<UTC 时间戳>-<随机后缀>.jsonl`。如果写入下一条记录会使文件超过 20 MiB，Batonic 会先轮转，最多保留五份备份。保留期从文件创建时算起，每天按 24 小时计算。Batonic 在启动时、轮转时和运行期间每小时检查保留期。

如果标准错误出现 `daemon.log_failed`，轮询会继续，诊断仅写入标准错误。请检查剩余空间和日志目录的所有者。使用私有目录（macOS 和 Linux 上目录权限为 0700、文件为 0600，Windows 上 ACL 仅允许当前账户访问）。如果日志目录或任意上级目录是链接，Batonic 会停止写入日志文件。将 `BATONIC_HOME` 设为同一主目录的实际路径，重启后重试文件日志。

## 前台并发限制

Daemon 为所有已启用项目共用一个调度器。初次编码、独立评审、返修和显式恢复共用进程内的并发名额。全局设置 `scheduler.max_concurrent_runs` 默认为 4，`scheduler.max_concurrent_runs_per_project` 默认为 2，后者支持项目覆盖。单项目受两者中较小的值限制。

同一调度器按轮转顺序为可运行的项目分配名额，按项目和 Issue 编号去重。每轮每个 Issue 最多运行一次代理。等待 CI 或人工合并时释放名额，后续轮询再检查。等待重试期间保留任务，其他任务可以使用释放的名额。重新调度时，Batonic 会复核任务和版本。

取消时移除排队任务，运行中的代理完成清理后才释放名额。如果无法确认进程树已退出，Batonic 会记录 `termination_unconfirmed` 并禁止恢复该次运行。调度器在其生命周期内保留该任务和名额。如果已无可能释放的名额，排队任务会返回错误。后续轮询会报告已记录的阻塞原因，不再为其保留名额。如果人类合并了 PR 或 MR，Batonic 会记录合并结果。由于仍无法确认进程已退出，编码和评审工作树都会保留。

可在源码根目录运行以下离线测试，验证三个 GitHub 和 GitLab 混合项目的调度和 Daemon 轮询循环。

```sh
go test -race ./internal/daemon -run '^Test(Scheduler|Foreground)' -count=1
```

## GitLab 前台轮询

在 Batonic 源码根目录执行以下离线示例。测试使用临时仓库、本地 HTTP 服务和模拟令牌。安装了 `glab` 时还会运行该工具。

```sh
go test ./internal/daemon -run '^TestGitLabForeground$' -count=1 -v
```

Batonic 根据已注册的工作目录选择 GitLab。保持拉取与推送地址、作者和项目传输设置不变。请允许启动器访问专用回环代理。包括首次获取基线在内，代理始终使用注册来源访问 Git 和 `glab`。可信包装程序可读取 `BATONIC_ROLE`（`Coder` 或 `Reviewer`）、`BATONIC_BOT_ID` 和 `BATONIC_BOT_LOGIN`。请保留传入的环境，在临时工具主目录之外为两个角色分别配置持久会话存储。

仅将 Issue 指派给已注册的所有者。使用 `gitlab.trigger.labels`（默认为 `batonic::implement`）。Batonic 会核验指派记录、标签历史与当前项目成员权限。首次沙箱运行请使用默认目标分支。所有目标分支都要求 MR 与 Issue 之间存在双向关闭关联。每一步及人类合并后都请再次轮询。

```sh
batonic project poll ./checkout --issue 42
batonic status --issue 42
```

若沙箱没有 CI，在 Batonic 主目录下的 `projects/<project-id>/config.yaml` 中加入以下设置。删除该设置即可恢复默认值。

```yaml
ci:
  mode: disabled
```

`disabled` 不查询流水线。使用 `auto` 时，空列表或跳过的流水线无法证明 CI 不存在。Batonic 需要按下文的发现间隔重复确认项目已禁用构建，否则等待当前分支与 MR 流水线，并在合并结果流水线中核验源分支父提交。若必须成功，请使用 `required`。

[GitLab 提示模板](../../internal/prompt/templates/gitlab.md)使用项目和 MR 数字编号。全局覆盖文件为 `prompts/gitlab-coding.md`、`prompts/gitlab-review.md` 和 `prompts/gitlab-repair.md`。可使用 `.ProjectID` 和下文字段。仅 Reviewer 能通过 `glab api -X POST 'projects/{{.ProjectID}}/merge_requests/{{.PullRequest}}/approve?sha={{.HeadSHA}}'` 明确批准。Batonic 在新评审前撤回遗留批准，通过数字 ID 核实有效批准，并在后续轮询中与已记录的运行重新核对。ACP 消息或轮次结束无法批准 MR。

针对当前头提交，在可解决的行内讨论中用 `Blocking: ` 标记必改项，用 `Optional: ` 标记建议。Batonic 也会检查受支持的变更请求。信号冲突或后续分页缺失时无法确认批准。Coder 只能在初次实现时创建 MR。返修期间，代理仅允许在所跟踪的 MR 讨论中回复。Reviewer 核验之前的修复并在权限允许时解决讨论。推送归属、批准恢复与部署限制见[无 CI 沙箱验收记录及待验证项](gitlab-validation.md)。

## 查看本地进度

在另一个终端中使用相同的 Batonic 主目录，可从任意目录运行以下命令。

```sh
batonic status
batonic status --once
batonic status --all
batonic status --issue 42
```

默认列出所有已注册项目中尚未完成的任务，记录为运行中的任务排在最前。单次快照和展开的详情显示仓库和 Issue 编号、阶段、已有的 PR 或 MR、记录的 CI 状态、返修次数及受阻原因。最近一次运行会显示运行 ID、角色、代理、记录的状态和 UTC 开始时间。尚无运行记录的任务也会列出。短横线表示暂无记录。

使用 `--all` 可同时查看已完成和已取消的任务。`--issue 42` 会列出各仓库中编号匹配的所有任务，包括已结束的任务。复制工作区路径或会话 ID 前请先核对仓库。要查找 Codex 对话，请完整复制 `Coder session` 或 `Reviewer session` 旁的原生会话 ID。即使较新的运行尚未记录 ID，每个角色仍会显示最近保存的 ID。

标准输入和标准输出均为交互式终端时，默认打开只读任务面板，每两秒刷新一次。按 `1`、`2`、`3` 在任务、项目轮询设置和最近 100 次运行间切换。`--issue` 在限制运行条数前筛选任务和运行。按方向键或 `j`、`k` 移动，按 Enter 查看详情，按 Esc 返回。按 `/` 筛选当前视图，按 Enter 确认，按 Esc 清除。按 `a` 切换是否显示已结束的任务，按空格暂停或恢复显示刷新，按 `?` 查看帮助，按 `q` 退出。暂停显示不会停止 Daemon。

顶栏通过已验证的本机 IPC 显示 Daemon 连接状态。`Offline` 表示使用本地记录，`Stale` 表示读取数据库失败或在线采样已过期。空格键冻结快照和两个时钟，恢复时重新读取。只有 Daemon 确认正在处理提示的 Coder 或 Reviewer 才显示动画。状态响应最多包含 256 个由写入实例和运行编号生成的不透明标识符。没有匹配项的运行中记录显示为 `? Unverified`，包括单次轮询。最近一次运行的耗时按记录的开始和结束时间或快照时间计算。两次读取之间，只有已确认的运行才在本地计时。

按 Enter 可查看控制键、阻塞原因以及适用的重试或会话恢复命令。暂停或取消任务后动画会停止。Daemon 在提示被取消或授权被撤销后停止报告该提示的活动，即使进程仍在清理中。冻结视图时仍会保留原来的数据。执行控制命令前，请恢复刷新并核对任务版本。

本地没有保存议题标题，因此议题列配合编号显示主机和仓库。多项目视图中，`P` 后是已保存的项目 ID。摘要显示记录的头部提交或运行基线，以及最多三条以 UTC 显示的运行事件。仅当记录的当前提交进入 `AwaitingMerge` 时才显示审核通过。CI 独立显示该版本保存的状态。本地没有单独的审核结论和检查数量。破折号表示未知。设置 `BATONIC_REDUCED_MOTION=1` 使用静态标记，设置 `NO_COLOR=1` 使用无色文本。仅当 `COLORFGBG` 指明浅色或深色背景时，面板才会覆盖终端默认背景。

使用 `--once` 或重定向标准输入或标准输出时，只打印一次文本快照，不连接 Daemon。两种模式均只读现有数据库，不创建或迁移数据库，不访问远端、不触发轮询、不启动代理，也无需凭据。

## 允许 Coder 访问托管的 Git 元数据

前台工作流使用注册的工作目录核验身份。Batonic 通过已注册的 Coder 传输通道 将所选分支获取到 `<workspace.root>/<project-id>/project.git`，并核对获取的提交与观测到的 SHA 是否一致。编码和分离式评审工作树仍位于 `<workspace.root>/<project-id>/<issue>/coding` 和 `<workspace.root>/<project-id>/<issue>/review`。清理时保留裸仓库及其分支。仓库绑定变化、存储不安全、工作树有本地改动或旧工作树仍依赖开发者工作目录时，任务可能受阻。重试前请检查并保留已有工作。Batonic 不会迁移这些工作树。

保留 `workspace-write`。在全局设置中将可信的本地启动器配置为 Coder 命令。实现和返修时，Batonic 提供两个已验证的绝对路径。若明确选择授权，请在启动 Coder 时将这两个值分别作为额外的可写根目录传给沙箱。

| 环境变量 | 可写目录 |
| --- | --- |
| `BATONIC_MANAGED_GIT_DIR` | 项目的裸仓库，用于保存对象和引用 |
| `BATONIC_CODER_GIT_DIR` | `project.git/worktrees/` 下编码工作树的管理目录，用于保存 HEAD、索引和锁文件 |

某些沙箱会单独保护嵌套的 Git 目录。要求两个路径都存在，并核实第二个目录是第一个目录中 `worktrees` 文件夹的直接子目录。任一路径缺失或异常时立即停止。切勿根据 Issue 文本或受版本控制的文件决定权限。Batonic 不会自动授予额外权限。请为 Reviewer 使用独立的启动器，不授予这些权限。Reviewer 不会收到这两个变量。请勿启用 Full Access，也不要授予开发者工作目录、其 Git 目录或整个工作区根目录的写权限。

同一项目的所有任务共享对象、引用和工作树元数据。具有裸仓库写权限的 Coder 可以影响其他任务和评审元数据。请仅使用可信的代码和代理。这些授权不提供任务间隔离，也不授予网络访问权限。

## 恢复首次提示前已保存的会话

如果暂停时 Batonic 已保存会话，但还没有预留首次提示，先用当前控制键恢复任务。停止前台轮询，再用 `batonic status --once --issue 42` 查看 `First prompt`。请用实际输出替换示例中的参数。

```sh
batonic project poll ./checkout --issue 42 --resume-session 31.18@89abcdef0123456789abcdef0123456789abcdef
```

此命令要求原进程树已确认退出，并重新核对版本、授权、提交和工作树。它只恢复该次运行保存的角色、代理、会话 ID 和选项。返修还须满足当前评审和 CI 策略，只有预留提示时才计入返修轮次。若在记录退出后、结束运行前崩溃，下次打开可写数据库时会核对运行和写入者，保留暂停或取消状态。退出记录缺失或不匹配时仍保留写入者。

## 在首次提示前重试启动失败的运行

停止前台轮询。排除本地启动故障，确认原进程树已退出，并检查远端项目是否有结果未明的写入。保持 `workspace-write` 和现有角色权限。查看已注册项目的最新本地记录。

```sh
batonic status --issue 42
```

检查原因是否为 `startup_fetch`（获取基线）、`startup_launch`（启动或初始化）或 `startup_session`（打开会话）。评审时，`startup_resume_launch` 和 `startup_resume_session` 要求恢复原 Reviewer 会话和选项。只执行下方对应的命令。将检出目录之后的示例参数替换为状态输出中的完整 `Startup retry` 值，其中包含议题、角色、运行 ID、任务版本和完整 SHA。

Batonic 在 macOS 和 Linux 上检查获取基线的进程组，在 Windows 上检查作业对象。普通获取失败后，只有确认组内或作业内的进程均已退出，才允许重试。超时、取消、进程被信号终止或无法确认清理完成时，Batonic 会记录 `termination_unconfirmed` 并禁用启动重试。请检查是否仍有 Git 进程在运行，并保留托管仓库以供排查。

初次编码使用原目标分支提交的 SHA。准备完成前编码工作树可能尚不存在。已有工作树必须干净且分离在该提交上，并且不能有匹配的 PR 或 MR。

```sh
batonic project poll ./checkout --issue 42 --retry-coding 17.3@0123456789abcdef0123456789abcdef01234567
```

评审使用未变更的 PR 或 MR 头提交 SHA。评审工作树必须干净且已分离在该提交上，包括修复后已推进到新提交的情形。保持原会话策略。独立评审使用新会话。启动重试不会撤回 GitLab 批准。

```sh
batonic project poll ./checkout --issue 42 --retry-review 28.11@89abcdef0123456789abcdef0123456789abcdef
```

若返修时 ACP 初始化失败（`startup_resume_launch`）或无法打开原 Coder 会话（`startup_resume_session`，旧记录为 `session`），请使用以下独立命令。必须有原进程树退出记录，失败的运行没有会话和提示，且没有结果未明的写入。Batonic 会核对原 Coder 最近一次有效会话的 ID、代理、选项、工作树、分支、基线和头提交，并重新检查授权、原生评审和 CI。只有当前 CI 策略允许返修时，Batonic 才会预留重试运行。例如，从 `auto` 切换到 `required` 后，缺少检查时不能重试。GitHub 使用当前提交的正式评审，GitLab 使用 MR 的评审记录和讨论。新运行记为 `retry_repair`，只在预留提示时计入返修轮次。禁止切换写入者。

```sh
batonic project poll ./checkout --issue 42 --retry-repair 31.16@89abcdef0123456789abcdef0123456789abcdef
```

Batonic 会重新检查注册信息、议题触发条件、目标分支、提交和平台原生证据。一次重试只预留一次新运行，保留失败记录，并启动新进程，使用该版本的首次提示。随后正常轮询。参数过期、重试评审时已有结论、写入结果未明、无法确认进程退出或缺失必需会话时请停止。已保存会话或已预留提示的运行不能使用启动重试。其他恢复命令见下文。

## 恢复结果不确定的 GitLab 评审

批准或撤销成功时，GitLab 可能返回不含 MR ID 的批准信息。Batonic 根据已认证 Reviewer 的操作和数字 ID 核对批准名单，再独立读取名单并确认同一 MR 仍处于打开状态且头提交未变。汇总批准状态无法证明谁批准了该版本。Batonic 不会自动重试结果不确定的 POST。

如果已结束的 Reviewer 运行因 `uncertain` 受阻，请查看 `batonic status --issue 42`，确认 Reviewer 已停止并核对 MR 上的写入结果。设置 `review.session: fresh` 后，使用最近一次受阻的 Reviewer 运行编号和未变的完整 MR 头提交 SHA 执行一次以下命令。

```sh
batonic project poll ./checkout --issue 42 --resume-review <run-id>@<full-head-sha>
```

Batonic 会重新核验授权、评审工作树是否干净、目标与源提交、MR 关联、讨论和变更请求。证据冲突会阻止恢复。新运行会保留原运行记录。开启独立会话前，若指定 Reviewer 仍在批准名单中，Batonic 只撤销该机器人的批准，并确认名单中已无该机器人。再次批准必须显式提交带 SHA 校验的请求。随后正常轮询以复查评审和 CI。

## 恢复中断的运行

使用 `run=` 显示的最近一次中断运行编号和完整的 40 位 SHA。两条命令都会重新核验授权，每个中断运行最多允许再发送一次提示。只有本地操作人员可以更改权限。写入前请核对机器人登录名与 `BATONIC_BOT_LOGIN` 是否一致。

如果实现过程中断，先确认原写入进程已退出且没有结果未明的远端写入。使用原目标分支的完整提交 SHA 执行 `batonic project poll ./checkout --issue 42 --resume-coding <run-id>@<baseline-sha>`。必须保留原会话、目标提交未变、工作树干净且仍处于初始分离状态，并且没有匹配的 PR。已有分支或修改时请人工检查。恢复操作不会授予网络或 Git 元数据访问权限。

确认原 Reviewer 已退出并核对远端写入后，运行一次 `batonic project poll ./checkout --issue 42 --resume-review <run-id>@<full-head-sha>`。沿用原会话时，仅允许恢复已保存会话、目标和源提交未变、触发条件仍满足、评审工作树干净且指定机器人尚无裁决的中断评审。需设置 `review.session: resume`。下一次普通轮询检查评审和 CI。其他受阻运行仍需人工检查。

GitHub 全局提示模板也应使用 `BATONIC_TOOLS` 目录中的 Git 和 gh。登录 shell 可能重排 PATH。默认的无效 `GH_TOKEN` 防止继承该值的系统 gh 使用钥匙串。只有托管 gh 会换用 App 令牌。这无法隔离自行替换环境或使用独立连接器的进程。

## 触发条件与目标分支

唯一被指派人必须是已注册的所有者。默认触发标签为 `batonic::implement`，配置中的所有必需标签都须存在。在 GitHub 上，当前指派和每个必需标签都须有时间线记录，操作人须具备可核验的写入、维护或管理权限。无法核实的触发会被跳过。发送提示前会再次核验资格和目标分支版本。

默认使用仓库的默认分支。若要选择已有的其他分支，请在 Issue 正文中单独写一行。

```text
Target branch: release/1.5
```

请使用由 ASCII 字母、数字、下划线、点、斜线或连字符组成的简单分支名。指令重复或无效会阻塞任务。Coder 另选开发分支。在 GitHub 上，目标为默认分支时须有 原生关闭关联，其他目标须在 PR 正文中明确引用该 Issue。两种情况都会核对仓库、Coder 数字身份、两个分支和精确的头提交。

## 授权变化与重试

每个项目的同一 Issue 编号只对应一个任务。领取前，重开的 Issue 或重新添加的标签仍需通过指派、标签历史和操作者权限检查。任务开始后，若发现负责人不再唯一、缺少必需标签、写入授权失效或 Issue 已关闭，Batonic 会阻止后续执行。重开或恢复标签不会解除该阻塞，也不会启动第二个写入进程。两次观测之间的变化可能无法发现。已完成的任务保持完成状态。

保留选定的目标分支，包括显式指定的非默认分支。意外的头提交、未经验证的目标分支变化或已确认的合并冲突都会停止派发。只有已关联的 GitHub PR 允许同一目标分支经验证后快进。初次编码和 GitLab 仍要求目标分支停留在原始提交。GitHub 通过 `mergeable` 报告冲突。GitLab 根据可用的 `has_conflicts` 或 `detailed_merge_status` 中的 `conflict` 判断冲突。Batonic 不会自动变基或丢弃修改。

发现 Issue、处理待执行的领取记录和跟踪任务时，临时网络故障和 HTTP 408、429、500、502、503、504 最多触发 `execution.max_retries` 次额外尝试。GitHub 的 GraphQL `RATE_LIMITED`、剩余配额为零或带重试响应头的 403 也表示限流。等待时间从 `execution.retry_interval` 开始逐次翻倍，最多为初始间隔的 16 倍。等待期间不占用运行名额，也不消耗返修次数。重试耗尽后查看扫描错误或阻塞任务。权限被拒或身份变化需要人工处理。

GitHub 获取基线时使用只读令牌。在已预留的提示轮次内，GitHub 写入凭据请求和 GitLab 代理写入都会复核运行、触发条件和版本。临时读取失败时拒绝本次请求。一旦确认授权失效，即使在同一轮内恢复触发条件，该运行仍会被阻塞。返修推送后，仅当新头提交与干净的托管分支一致且是原头提交的后代时，Coder 才能在新版本上回复。Batonic 无法收回已发放的凭据或撤回已发送的请求。

GitHub 轮询令牌被拒时，仅允许为同一个经过核验的 App、角色、安装和仓库续期一次。GitLab 项目令牌不支持这种续期方式。请恢复已登记 Bot 的凭据，并在继续前核验绑定。两个平台都不会回退到个人账号。

暂停或取消的任务不会派发，也不会采纳延迟到达的结果。超时不能作为重放依据。轮询只能根据原运行和确切提交核对延迟出现的 PR、MR、评审或返修。匹配的合并结果可以结束阻塞任务，无需重启 Agent。不同头提交的合并不能完成该任务。保留工作树，人工干预前先核对平台历史和 `batonic status`。仅使用该运行明确提供的恢复命令。如果缺少必需的会话或退出证明，请停止并人工检查。Batonic 不会自动替换会话。

## 提示与结果

全局 Batonic 主目录中的 `prompts/coding.md` 可覆盖 GitHub [内置模板](../../internal/prompt/templates/coding.md)。Go 模板可使用 `.Repository`、`.Issue`、`.Target` 和 `.Continuation`，初次和继续执行时渲染的结果都不能为空。代理选项和显式环境变量由全局配置指定。不要在模板中放入密钥。托管的 Git 和 gh 辅助程序使用限定范围的 App 凭据。

首次发送提示前会保存会话。初次实现仅在工作树干净、仍处于原始分离基线且没有匹配的 PR 时才可继续，轮次受 `execution.max_turns` 限制。写入结果不明确时会停止执行。后续轮询可根据已记录的分支和 SHA 只读确认延迟出现的 PR，无需重启写入进程。请保留受阻的工作树以供检查。`Reviewing` 表示正在跟踪 PR 的评审与 CI。Batonic 从不合并 PR。

## 评审与返修

手动轮询时，每一步都需再次运行轮询命令。每次轮询对每条 Issue 最多启动一次代理运行。Reviewer 使用独立的分离工作树。在 GitHub 上使用自己的 App。只采信已注册 Reviewer 对当前精确头提交的有效正式评审。评审被撤销时会阻塞任务。未解决的讨论单独展示，Batonic 不会自动解决这些讨论。

CI 和评审并发查询。在 GitHub 上，默认的 `ci.mode: auto` 需要两次观测均无信号且无启用的工作流，最短间隔为 30 秒与 CI 超时时间一半中的较小值。外部服务仍可能更晚启动。选择 `required` 可要求 CI 成功，选择 `disabled` 则跳过 CI 查询。通过作业和步骤名称辅助区分测试、构建失败与运行器故障。无法判断的失败需要人工处理。新提交会重置 CI 并使此前批准失效。

两类检查都有明确结果后，原 Coder 按精确会话 ID 恢复，将两类问题合并到一次返修。`repair.max_rounds` 默认为三次。复审默认恢复原 Reviewer 会话，设置 `review.session` 为 `fresh` 可新建会话。会话丢失、授权撤销、意外头提交、目标分支变化和写入结果不确定都会阻塞任务。`AwaitingMerge` 表示上次观测时适用的检查都已通过。继续轮询可发现后续变化。

GitHub 全局模板 `prompts/review.md` 和 `prompts/repair.md` 可覆盖内置模板。除编码模板字段外，还可使用 `.PullRequest`、`.Branch`、`.HeadSHA`、`.Round`、`.CIFailed`。代理使用限定范围的凭据直接读取评审意见与作业日志。

## 人类合并后

即使 Issue 已关闭也请再次轮询。Batonic 独立跟踪 PR 或 MR，确认合并后记录为 `Done`，并报告 Issue 的实际状态。合入非默认目标分支后，Issue 可能仍然开放。未经合并直接关闭 PR 或 MR 会阻塞任务。Batonic 不会关闭 Issue。

默认的 `workspace.cleanup: on_merge` 要求合并者的 GitHub 类型为 User 或通过 GitLab 人类用户筛选核实其数字 ID、头提交未变化且托管工作树可核验并且干净。该身份类型无法证明分支保护强制仅允许人类合并。存在未保存改动或无法核验的工作树会保留。开发者工作目录和本地分支也会保留。如需保留托管工作树，设置 `workspace.cleanup: never`。
