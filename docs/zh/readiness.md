# M8 发布准备

[English](../readiness.md) · [路线图](roadmap.md) · [验收标准](requirements.md)

**仅授权预览版。** 仓库所有者允许在文档 PR 通过独立审核和 CI 并合并后，由另一位操作员发布 `v0.1.0-beta.1`。[发布页](https://github.com/xiefenga/batonic/releases)计划提供 `darwin`、`linux` 和 `windows` 各自的 `amd64` 和 `arm64` 未签名 ZIP 包及 `checksums.txt`。[本地快照步骤](distribution.md)不会发布这些文件。

**稳定版仍暂缓发布。** M8、[#140](https://github.com/xiefenga/batonic/issues/140)、[#23](https://github.com/xiefenga/batonic/issues/23) 和 [#72](https://github.com/xiefenga/batonic/issues/72) 保持开放。继续暂停真实 GitLab CI 验证。不得为本清单启用流水线或配置运行器。

## 离线复现

各目标系统使用 Go 1.25+、Git 和已缓存的模块。在可信源码树中运行，不提供个人凭据，不设置可选测试变量或集成标签。静态检查、竞态检测和漏洞工具见[本地检查](../../README.md#local-checks)。漏洞数据库可能需要联网。

```sh
go test -count=1 ./...
go test -count=1 -v ./internal/daemon ./internal/cli -run 'Test(SameIssueAcrossProjects|OpenIssueAfterReleaseMerge|ServiceLifecycle)$'
go test -count=1 -v ./internal/platform/github -run '^TestApprovalWithNullDecision$'
```

## 场景矩阵

行号按需求顺序排列。共享测试覆盖通用规则，平台列列出补充测试，包括注入模拟平台事实的调度测试。横线表示未单列测试，N/A 表示该平台不适用。临时 SQLite、本地仓库、模拟 API 和脚本化 ACP 对端无法证明真实授权、模型行为或服务启动。崩溃边界见[恢复验证](polling.md)。

| # | 场景 | 共享 | GitHub | GitLab | 待验证 |
|---|---|---|---|---|---|
| 1 | 轮询十次，仅一个写入者和一个 PR/MR | `TestConcurrentClaimsAndWriters` | `TestOfflineIssueToPullRequest` | `TestTriggerEvidence`, `TestGitLabForeground` | 用多个候选负责人复测并统计 MR。 |
| 2 | 标签缺失、负责人或授权不明 | `TestPickup` | `TestRejectInvalidEvidence` | `TestAssignmentOrder`, `TestLabelRemoval` | 检查跳过原因，确认无启动。 |
| 3 | 两个有本地改动的项目均有 #42 | `TestIndependentWorktrees` | `TestSameIssueAcrossProjects` | — | 补测 GitLab 和混合注册。 |
| 4 | 正常结束但未创建 PR/MR | `TestCoding` (workflow) | `TestOfflineStopConditions` | — | 在 GitLab 验证同一执行、轮次上限和零返修。 |
| 5 | 创建后崩溃 | — | `TestCrashDuringImplementation/creation` | `TestRecoverMergedMR`, `TestGitLabForeground/crash` | 在创建边界终止进程，检查重复创建。 |
| 6 | 旧页面写入问题与 CI 同时失败 | `TestEvaluation` | `TestOfflineCombinedRepair` | `TestGitLabForeground/auto` | 用真实失败验证原 Coder 读取两类反馈且只返修一次。 |
| 7 | 重启前插入会话 B | `TestRestoreExactSession`, `TestIndependentReviews` | `TestResumeInterruptedReview` | `TestGitLabForeground/recover` | 逐适配器验证两种 Reviewer 策略。 |
| 8 | B 到达后 A 才获批 | `TestEvaluation` | `TestReviewVerdicts` | `TestPipelineRace` | 同时注入迟到审核和 CI，核对返修次数。 |
| 9 | 仅有汇总批准 | — | N/A | `TestVerdict`, `TestApprovalPostconditions` | 逐版本确认必须有指定机器人对当前版本的批准。 |
| 10 | 汇总结论为空且有过时讨论 | — | `TestApprovalWithNullDecision` | N/A | 单独核对合并限制与审核结论。 |
| 11 | 凭据过期或身份变化 | `TestCredentialRotation` | `TestRejectedPollingToken`, `TestRejectCredentialMismatch` | `TestVerifyProject` | 跨过期点验证身份不变或安全停止。 |
| 12 | 作者、提交者、推送者和 PR/MR 创建者 | — | `TestManagedAttribution` | `TestGitLabProcesses` | 在平台核对实际推送活动和关联账号。 |
| 13 | 第二行返修、回复与独立审核 | — | `TestOfflineCombinedRepair` | `TestGitLabForeground` | 同时核对逐行归属、讨论和数字身份。 |
| 14 | CI 迟到、不存在或必需 | `TestCIObservationWindow`, `TestEvaluation` | `TestCIOutcomes` | `TestPipelineEvidence` | 实测等待、确认跳过和必需检查超时。 |
| 15 | 三次返修后仍失败 | `TestEvaluation/fourth repair` | — | — | 连续三轮后重启，确认仍阻塞且无第四次写入。 |
| 16 | 权限冲突、会话丢失或需人工输入 | `TestRefuseUnsafeRestoration`, `TestTurnBlocks`, `TestControlsPreserveBlocks` | — | — | 检查 CLI 原因，确认权限和会话 ID 未变。 |
| 17 | 项目或分支覆盖提示词 | `TestInvalidSettings`, `TestRevisionPrompts` | — | — | 加入分支配置并核对提示词与本地错误。 |
| 18 | 合入非默认分支，议题未关闭 | — | `TestOpenIssueAfterReleaseMerge` | `TestGitLabForeground` (main) | 在 GitLab 发布分支复测，确认不重新领取或关闭。 |

## 原生与真实环境证据

每个单元格都要逐项执行上表适用的场景。六个组合均待完整验收，历史运行仅覆盖部分场景。

| 平台 | macOS | Windows | Linux |
|---|---|---|---|
| GitHub | arm64 部分覆盖第 1、6、12–13 项 | 待验证 | 待验证 |
| GitLab | 待完整验收 | 待完整验收 | 待完整验收 |

GitHub [PR #4](decisions.md#私有沙箱实验) 是独立实验。Batonic 验证了 [PR #5 的身份归属](github-validation.md)、[十次轮询](issue-validation.md)和 [PR #11 的审核与返修](review-validation.md)。Pi 执行预设命令，CI 失败信号由测试注入。[GitLab CE 19.7](gitlab-validation.md) 在无流水线时验证了机器人令牌轮换、身份归属、返修和人工合并。该部署的证据与操作系统验收分开记录。

### 2026-12-30 本地检查

主机运行 macOS 27.3 (26C62) arm64，使用 Go 1.27.5、Git 2.54.0、gh 2.108.0、glab 1.141.0 和 GoReleaser 2.20.7。本次检查未运行真实 ACP 智能体。除另有说明外，结果均适用于 `8c0997590a29`。

| 范围 | 实测结果 | 限制 |
|---|---|---|
| 离线测试与归档包 | `8c0997590a29` 和 `e26f3b399dcf` 均通过默认测试套件，涵盖全部 18 行引用的测试。这两个版本和 `3e5b5066aaa7` 各自的六个归档包校验和均匹配。 | 未在本地运行 Windows 二进制文件。校验和无法验证安装是否成功。 |
| macOS 图形会话 | 临时 LaunchAgent 运行 `3e5b5066aaa7`，升级到 `8c0997590a29` 后重启并回滚。空格路径、IPC 重载、拒绝第二个守护进程启动和卸载检查均通过。数据库结构版本 13 的状态得以保留。 | 登录、睡眠、唤醒和跨用户访问仍待验证。 |
| 钥匙串与迁移 | 通过 shell 和 launchd 分别测试了不同角色的模拟凭据替换和删除。独立数据库副本从结构版本 11 迁移到 13，重新打开后通过完整性、外键和数据保留检查。 | 未测试钥匙串锁定、真实令牌轮换或数据库结构降级。 |
| Debian 12.15 容器 | 在 arm64 和模拟的 amd64 环境中以非特权用户运行，均通过相同的二进制文件升级和回滚检查，拒绝其他 UID 访问 IPC，在 SIGKILL 后恢复，卸载后仍保留状态。进程回收测试通过。 | 未验证原生 Linux 登录、systemd 用户服务或 Secret Service。 |
| GitHub 沙箱 | 只读检查确认了 PR #5 和 #11 各自的账号关联、blame 结果和两次推送。Reviewer 在 #5 上模拟推送返回 403。#11 的修改请求和批准分别匹配对应版本。 | 默认分支未受保护。组织审批和受保护分支限制仍待在 [#23](https://github.com/xiefenga/batonic/issues/23) 中验证。 |

#23 的真实令牌过期检查早前已在 `a6d56fb` 上执行。本次未针对 [#72](https://github.com/xiefenga/batonic/issues/72) 重新运行 GitLab 验证。继续暂缓真实流水线验证。

### 2026-12-30 Windows 与 WSL 2

[Windows 报告](https://github.com/xiefenga/batonic/issues/140#issuecomment-8206745534)和 [WSL 2 报告](https://github.com/xiefenga/batonic/issues/140#issuecomment-8206986298)列出了 `d04704c57ddf` 的完整工具版本、跳过项及全部 18 项结果。所列测试使用模拟平台和脚本智能体，均在离线环境通过。两次运行均未完成真实 GitHub 或 GitLab 工作流验收。

两台主机均核对了每个版本全部六个未签名归档的 SHA-256、文件布局和构建元数据，各自仅执行本系统的 amd64 程序。两者均从 `3e5b5066aaa7` 升级到 `8c0997590a29`，恢复首版程序后安装 `d04704c57ddf`。帮助、版本、守护进程查询、重载和正常停止均通过。程序回滚和卸载后仍保留模拟状态，数据库结构版本为 13，完整性和外键检查通过。两台主机并发启动四次均只运行一个实例，进程树取消测试通过。均未用第二个真实账号验证跨用户拒绝访问。

#### Windows 11 Pro 10.0.26300.10251 (amd64)

- 仅 LF 工作副本通过 lint，默认 CRLF 工作副本出现 gofmt 错误。两次启用缓存的竞态检测均在测试进程退出后手动中断了 Go 驱动程序。仅禁用测试缓存的 `go test -race -count=1 ./...` 成功完成。
- 受限权限的交互式登录计划任务成功启动各版程序。命名管道 IPC 接受当前账号，两端均拒绝替换后的 SID。强制终止后手动启动计划任务可恢复。凭据管理器在交互会话和计划任务读取、替换模拟凭据时保持角色隔离。删除验证通过，未测试凭据库锁定。
- 尝试睡眠时系统意外重启。重启后交互式登录自动启动了单个实例，轮询恢复并按预期因工作副本缺失而失败。尚未验证正常睡眠唤醒和单独注销再登录。清理时确认任务、进程和程序均已移除，再清除模拟状态、凭据和临时文件。

#### WSL 2.7.14.0 · Ubuntu 26.04.1 LTS (linux/amd64)

- 在 ext4 和 systemd 259.5 环境中，切换 shell 后用户服务持续运行。Unix 套接字和锁归当前用户所有，权限为 `0600`。SIGTERM 后及 SIGKILL 遗留套接字后均可通过显式重启恢复。独立数据库副本从结构版本 11 迁移到 13。
- 默认用户总线缺少 Secret Service，凭据测试安全失败。隔离总线上的 GNOME Keyring 50.0 通过角色凭据轮换、服务访问和删除检查。锁定后返回脱敏错误。原地解锁失败，重启私有密钥环后恢复访问。
- 发行版重启后，用户管理器无人值守启动失败（`Result=resources`），用户总线和守护进程均未运行。操作员启动管理器后，已启用的单元自动启动，IPC 正常，待处理任务和操作均保留。清理时移除了单元、链接、进程、套接字、程序、测试数据和私有密钥环。linger 始终关闭。

两起异常的原因均未查明，也未证实与 Batonic 有关。WSL 2 的结果无法验证桌面 Linux 登录注销、挂起恢复或密钥环自动解锁。

## 操作指南

1. 按[分发指南](distribution.md)使用 GoReleaser 2.20.7 构建未签名快照。核对可信摘要、帮助和版本。使用私有目录，全程使用同一普通账号。在服务 PATH 中提供 Git 和 gh 或 glab。[实验](decisions.md)使用了 gh 2.108.0 与 glab 1.141.0，尚无法确定最低 CLI 或操作系统版本。
2. 按[注册指南](registration.md)配置限定仓库的两个 GitHub App 或独立的 GitLab 项目机器人。核对数字身份、作者、分支保护和绕过规则。密钥保存在系统凭据库，Reviewer 的 Git 权限只读。GitLab api 仍允许广泛写入，须单独实施分支保护。工作树允许执行本机命令，启用写入前须信任项目及触发者。仅允许全局覆盖提示词。
3. 获得授权后先运行 `batonic project poll ./checkout --issue 42`。每次轮询均可能写入远端。用 `batonic status --issue 42 --once` 检查后再选择是否启用[用户级启动](services.md)。用 `batonic daemon status` 检查存活状态，用 `batonic status --history --limit 10` 查看脱敏历史。
4. 轮换前等待执行结束，停止守护进程并确认退出。GitLab 重新注册时提供两个当前令牌并保持机器人 ID 不变。GitHub 注册按 App ID 复用已保存的密钥。密钥丢失或泄露时先在平台撤销，在原绑定和新密钥验证通过前保持停止。不要假定私钥会自动替换。切勿改用个人令牌。
5. 启动失败时核对登录账号、PATH、主目录、IPC 归属和凭据库解锁状态。阻塞时检查已保存的执行、会话、提交、远端活动与本地修改。保留工作树，仅按对应执行的[恢复指南](polling.md)操作。不得重放结果不明的写入。升级前停用自动启动，停机备份状态及 SQLite 附属文件。旧版无法写入结构版本 13。核对现场后仅恢复兼容的程序与状态。

### ACP v1 兼容性

[独立实验](decisions.md#已有实验及限制)与 [Batonic 适配器测试](agent-validation.md)范围不同。后者在 macOS arm64 使用本地模拟服务。Codex ACP 2.18.0 配 CLI 0.180.0、Claude Agent ACP 0.120.1 配 SDK 0.3.355 均按 ID 恢复。Pi ACP 0.0.36 配 Pi 1.11.0 加载并回放。三者均验证了工具、取消权限请求与中断。Antigravity CLI 1.6.4 在创建会话前因认证要求停止，所声明的恢复能力尚未验证。真实模型、长会话及其他系统须分别验证。

## 发布清单

稳定版发布前须完成以下验证，须另行授权并使用专用临时账号。离线复现无需执行以下操作。

- [ ] 在 [#140](https://github.com/xiefenga/batonic/issues/140) 逐项记录平台、系统版本、架构、提交、工具版本、日期、预期与实测结果、脱敏证据及跳过项。覆盖 amd64 和 arm64。验证安装、空格路径、升级、迁移、回滚和卸载。
- [ ] 分别验证 LaunchAgent 与钥匙串、任务计划程序与凭据管理器、systemd 用户服务与 Secret Service。用专用账号执行[服务检查](services.md)及[原生凭据测试](decisions.md)。验证模拟凭据写入、读取、删除，凭据库锁定时安全失败，登录、睡眠唤醒、同用户 IPC、拒绝跨用户访问、单写入者、子进程回收与重启恢复。
- [ ] 按 [#23](https://github.com/xiefenga/batonic/issues/23) 检查组织审批、安装复用与令牌过期。重现两行文件返修。在两个平台核对 `git log --format=fuller`、默认 `git blame`、关联账号、推送事件、PR/MR 作者、回复及对应提交的独立 Reviewer ID。
- [ ] 按 [#72](https://github.com/xiefenga/batonic/issues/72) 重跑 GitHub 专用验收。检查 GitLab 各版本的审批、讨论及合并限制。在明确解除真实 GitLab CI 暂停要求前，分支、MR、合并结果流水线及 CI 联合返修均保持待验证。
- [ ] 人工复核六个组合、支持版本、跳过项、安全限制与未解决的失败。缺少必需证据或仍有暂停要求时不得发布稳定版。发布验证期间仍由人类手动合并。仅注册 Merger 不授予合并权限。
