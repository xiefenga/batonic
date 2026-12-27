# 运行一次 GitHub 工作流

[项目注册](registration.md) · [路线图](roadmap.md) · [English](../polling.md)

仅对已注册的可信工作目录运行此命令。它能以代理的权限执行本地工具、推送分支、创建 PR、提交评审和推送返修。工作树不提供操作系统级沙箱。请单独核实目标分支保护及仅允许人类合并的限制。升级前请备份已有数据库。任务迁移会保留注册信息，旧版程序无法打开版本 3 的数据库。

```sh
batonic project poll ./checkout --issue 42
```

省略 `--issue 42` 可检查跟踪中的 PR 并扫描所有打开的 Issue。注册本身不会启用轮询。前台进程按顺序处理符合条件的 Issue，输出任务状态和跳过原因后退出。任务受阻时返回非零退出码。后台调度与崩溃恢复仍在计划中。

## 允许 Coder 访问托管的 Git 元数据

前台 GitHub 工作流使用注册的工作目录核验身份。Batonic 通过限定授权范围的 HTTPS 将所选分支获取到 `<workspace.root>/<project-id>/project.git`，并核对获取的提交与观测到的 SHA 是否一致。编码和分离式评审工作树仍位于 `<workspace.root>/<project-id>/<issue>/coding` 和 `<workspace.root>/<project-id>/<issue>/review`。清理时保留裸仓库及其分支。仓库绑定变化、存储不安全、工作树有本地改动或旧工作树仍依赖开发者工作目录时，任务可能受阻。重试前请检查并保留已有工作。Batonic 不会迁移这些工作树。

保留 `workspace-write`。在全局设置中将可信的本地启动器配置为 Coder 命令。实现和返修时，Batonic 提供两个已验证的绝对路径。若明确选择授权，请在启动 Coder 时将这两个值分别作为额外的可写根目录传给沙箱。

| 环境变量 | 可写目录 |
| --- | --- |
| `BATONIC_MANAGED_GIT_DIR` | 项目的裸仓库，用于保存对象和引用 |
| `BATONIC_CODER_GIT_DIR` | `project.git/worktrees/` 下编码工作树的管理目录，用于保存 HEAD、索引和锁文件 |

某些沙箱会单独保护嵌套的 Git 目录。要求两个路径都存在，并核实第二个目录是第一个目录中 `worktrees` 文件夹的直接子目录。任一路径缺失或异常时立即停止。切勿根据 Issue 文本或受版本控制的文件决定权限。Batonic 不会自动授予额外权限。请为 Reviewer 使用独立的启动器，不授予这些权限。Reviewer 不会收到这两个变量。请勿启用 Full Access，也不要授予开发者工作目录、其 Git 目录或整个工作区根目录的写权限。

同一项目的所有任务共享对象、引用和工作树元数据。具有裸仓库写权限的 Coder 可以影响其他任务和评审元数据。请仅使用可信的代码和代理。这些授权不提供任务间隔离，也不授予网络访问权限。

## 恢复中断的运行

使用 `run=` 显示的最近一次中断运行编号和完整的 40 位 SHA。两条命令都会重新核验授权，每个中断运行最多允许再发送一次提示。只有本地操作人员可以更改权限。写入前请核对机器人登录名与 `BATONIC_BOT_LOGIN` 是否一致。

如果实现过程中断，先确认原写入进程已退出且没有结果未明的远端写入。使用原目标分支的完整提交 SHA 执行 `batonic project poll ./checkout --issue 42 --resume-coding <run-id>@<baseline-sha>`。必须保留原会话、目标提交未变、工作树干净且仍处于初始分离状态，并且没有匹配的 PR。已有分支或修改时请人工检查。恢复操作不会授予网络或 Git 元数据访问权限。

确认原 Reviewer 已退出并核对远端写入后，运行一次 `batonic project poll ./checkout --issue 42 --resume-review <run-id>@<full-head-sha>`。仅允许恢复已保存会话、目标和源提交未变、触发条件仍满足、评审工作树干净且指定机器人尚无裁决的中断评审。需设置 `review.session: resume`。下一次普通轮询检查评审和 CI。其他受阻运行仍需人工检查。

全局提示模板也应使用 `BATONIC_TOOLS` 目录中的 Git 和 gh。登录 shell 可能重排 PATH。默认的无效 `GH_TOKEN` 防止继承该值的系统 gh 使用钥匙串。只有托管 gh 会换用 App 令牌。这无法隔离自行替换环境或使用独立连接器的进程。

## 触发条件与目标分支

唯一被指派人必须是已注册的所有者。默认触发标签为 `batonic::implement`，配置中的所有必需标签都须存在。当前指派和每个必需标签都须有时间线记录，操作人须具备可核验的写入、维护或管理权限。无法核实的触发会被跳过。发送提示前会再次核验资格和目标分支版本。

默认使用仓库的默认分支。若要选择已有的其他分支，请在 Issue 正文中单独写一行。

```text
Target branch: release/1.5
```

请使用由 ASCII 字母、数字、下划线、点、斜线或连字符组成的简单分支名。指令重复或无效会阻塞任务。Coder 另选开发分支。目标为默认分支时须有 GitHub 原生关闭关联，其他目标须在 PR 正文中明确引用该 Issue。两种情况都会核对仓库、Coder 数字身份、两个分支和精确的头提交。

## 提示与结果

全局 Batonic 主目录中的 `prompts/coding.md` 可覆盖[内置模板](../../internal/prompt/templates/coding.md)。Go 模板可使用 `.Repository`、`.Issue`、`.Target` 和 `.Continuation`，初次和继续执行时渲染的结果都不能为空。代理选项和显式环境变量由全局配置指定。不要在模板中放入密钥。托管的 Git 和 gh 辅助程序使用限定范围的 App 凭据。

首次发送提示前会保存会话。初次实现仅在工作树干净、仍处于原始分离基线且没有匹配的 PR 时才可继续，轮次受 `execution.max_turns` 限制。写入结果不明确时会停止执行。后续轮询可根据已记录的分支和 SHA 只读确认延迟出现的 PR，无需重启写入进程。请保留受阻的工作树以供检查。`Reviewing` 表示正在跟踪 PR 的评审与 CI。Batonic 从不合并 PR。

## 评审与返修

每一步都需再次运行轮询命令。每次轮询对每条 Issue 最多启动一次代理运行。Reviewer 使用独立的分离工作树和自己的 GitHub App。只采信已注册 Reviewer 对当前精确头提交的有效正式评审。评审被撤销时会阻塞任务。未解决的讨论单独展示，Batonic 不会自动解决这些讨论。

CI 和评审并发查询。默认的 `ci.mode: auto` 需要两次观测均无信号且无启用的工作流，最短间隔为 30 秒与 CI 超时时间一半中的较小值。外部服务仍可能更晚启动。选择 `required` 可要求 CI 成功，选择 `disabled` 则跳过 CI 查询。通过作业和步骤名称辅助区分测试、构建失败与运行器故障。无法判断的失败需要人工处理。新提交会重置 CI 并使此前批准失效。

两类检查都有明确结果后，原 Coder 按精确会话 ID 恢复，将两类问题合并到一次返修。`repair.max_rounds` 默认为三次。复审默认恢复原 Reviewer 会话，设置 `review.session` 为 `fresh` 可新建会话。会话丢失、授权撤销、意外头提交、目标分支变化和写入结果不确定都会阻塞任务。`AwaitingMerge` 表示上次观测时适用的检查都已通过。继续轮询可发现后续变化。

全局 `prompts/review.md` 和 `prompts/repair.md` 可覆盖内置模板。除编码模板字段外，还可使用 `.PullRequest`、`.Branch`、`.HeadSHA`、`.Round`、`.CIFailed`。代理使用限定范围的凭据直接读取评审意见与作业日志。

## 人类合并后

即使 Issue 已关闭也请再次轮询。Batonic 独立跟踪 PR，确认合并后记录为 `Done`，并报告 Issue 的实际状态。合入非默认目标分支后，Issue 可能仍然开放。未经合并直接关闭 PR 会阻塞任务。Batonic 不会关闭 Issue。

默认的 `workspace.cleanup: on_merge` 要求合并者的 GitHub 类型为 User、头提交未变化且托管工作树可核验并且干净。该身份类型无法证明分支保护强制仅允许人类合并。存在未保存改动或无法核验的工作树会保留。开发者工作目录和本地分支也会保留。如需保留托管工作树，设置 `workspace.cleanup: never`。
