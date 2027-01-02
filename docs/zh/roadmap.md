# Batonic 开发路线图

[项目首页](../../README.md) · [需求与验收标准](requirements.md) · [架构设计](architecture.md) · [技术选型与验证](decisions.md) · [English](../roadmap.md)

新项目默认 `personal`，使用指定主机的个人 CLI 登录。`single-bot` 只注册 Coder，二者使用独立本地评审。`dual-bot` 使用两个平台身份并要求原生评审。升级后旧项目仍为双机器人。所有模式都按主机、仓库和数字用户 ID 核验，失败时停止。详见[注册](registration.md)和[本地评审信任边界](architecture.md#本地评审证据与信任边界)。

**M0、M1、M3 和 M4 已完成。** M2 仍有 [#23](https://github.com/xiefenga/batonic/issues/23) 待验收，M5 正在开发，M6 已实现，仍待真实环境及跨平台验证，M7 已完成并通过离线恢复验收，M8 正在开发。独立[技术实验](decisions.md)为设计提供依据。每个阶段都要用 Batonic 自身完成相应验收。

M0 后可并行推进 M1 和 M2，M3 使用两者的实现，其沙箱结果不能证明 M2 的分支保护或组织审批生效。先以前台单项目方式跑通 GitHub，再接入 GitLab，随后扩展为全局 Daemon。开发全过程覆盖 macOS、Windows 和 Linux。

路线图维护范围和验收条件。当前阶段按可复现的测试场景拆分 GitHub Issues，关联实现 PR。具体任务状态由 GitHub 维护，后续阶段根据验证结果再细化。

GitHub 协作统一使用英文。每个 [Issue](https://github.com/xiefenga/batonic/issues) 归入对应的 [Milestone](https://github.com/xiefenga/batonic/milestones)，添加 `type:*` 和 `priority:*` 标签。仅在明确派发自动编码任务时添加 `batonic::implement`。

## M0 · 工程基础

- [x] 建立 Go Module、CLI 入口、帮助与版本测试、设计文档和开发规范。
- [x] 确定 [M0 工具与许可证](decisions.md#m0-工程选型)。
- [x] [M0-1](https://github.com/xiefenga/batonic/issues/1) · P0 · 添加 Apache-2.0 许可证并在 README 中链接。
- [x] [M0-2](https://github.com/xiefenga/batonic/issues/2) · P0 · 引入 Cobra，保留帮助、版本与退出行为。
- [x] [M0-3](https://github.com/xiefenga/batonic/issues/3) · P1 · 使用 `log/slog` 记录结构化日志，测试输出隔离与脱敏。
- [x] [M0-4](https://github.com/xiefenga/batonic/issues/4) · P0 · 配置格式检查、vet 和 golangci-lint v2。
- [x] [M0-5](https://github.com/xiefenga/batonic/issues/5) · P0 · 配置三平台 GitHub Actions、数据竞争和漏洞检查，以及 Dependabot。

M0-1 可独立推进。M0-3 和 M0-4 依赖 M0-2，M0-5 依赖 M0-4。

**验收** — 三个平台无需外部账号即可构建、测试、查看帮助与版本。完成五项任务并通过自动化检查。

## M1 · ACP 执行环境

[适配器验证](agent-validation.md) · [macOS CI 覆盖范围](https://github.com/xiefenga/batonic/issues/35)

- [#11](https://github.com/xiefenga/batonic/issues/11) · 启动配置的 ACP Server，协商能力，并行处理协议和诊断流，处理退出、超时、取消及进程树回收。
- [#14](https://github.com/xiefenga/batonic/issues/14) · [#15](https://github.com/xiefenga/batonic/issues/15) · 创建会话并保留精确 ID，支持 `session/resume` 及 `session/load` 与回放，区分 Turn 结束和任务完成。
- [#16](https://github.com/xiefenga/batonic/issues/16) · 先验证 Codex，再测 Claude Code、Pi 和 Antigravity。逐个记录版本、文件修改、终端调用、权限继承、额外授权、多轮执行和中断行为。

**验收** — 创建 A 后退出，再创建 B，用第三个进程按 ID 恢复 A 并继续原任务。ID 丢失或权限冲突时阻塞，明确记录不支持的能力。

## M2 · GitHub 接入、身份与工作区

[注册指南](registration.md) · [沙箱验收记录](github-validation.md)

- [#17](https://github.com/xiefenga/batonic/issues/17) · [#18](https://github.com/xiefenga/batonic/issues/18) · [#22](https://github.com/xiefenga/batonic/issues/22) · 加载全局设置和允许的本机项目差异。识别 Git Remote、核对 Owner、检查依赖，并通过 SQLite 保存注册信息。
- [#13](https://github.com/xiefenga/batonic/issues/13) · [#19](https://github.com/xiefenga/batonic/issues/19) · [#20](https://github.com/xiefenga/batonic/issues/20) · [#21](https://github.com/xiefenga/batonic/issues/21) · 引导 Manifest 注册、安装和仓库选择。按 `{username} Batonic {role}` 注册两个 App。安全保存密钥、限制令牌范围并续期、隔离 Git 和 `gh`，诊断分支保护缺失。
- [#12](https://github.com/xiefenga/batonic/issues/12) · [#23](https://github.com/xiefenga/batonic/issues/23) · 准备独立编码和审查 worktree，复用稳定路径并保留未提交内容。验证组织审批、安装复用和跨令牌有效期的执行。
- [#23](https://github.com/xiefenga/batonic/issues/23) · 用 Batonic 复现[沙箱 PR #4](decisions.md#私有沙箱实验)。用 `git log --format=fuller` 和 `git blame` 检查两次提交，再核对平台账号关联、仓库活动与 PR 作者。

**验收** — 核对人类作者、Coder Bot 提交者、推送和 PR 身份、邮箱关联、签名要求、Bot ID、仓库授权范围和 Reviewer 推送被拒。在具备条件的沙箱验证目标分支拒绝 Bot 直接写入和合并。无法强制核验时警告，用户原工作目录保持不变。

## M3 · GitHub Issue 到 PR

[前台轮询](polling.md) · [沙箱验收](issue-validation.md)

- [#39](https://github.com/xiefenga/batonic/issues/39) · [#42](https://github.com/xiefenga/batonic/issues/42) · 实现 Project、Task 和 Run 持久化、工作流纯决策、待执行动作和 Issue 去重。
- [#40](https://github.com/xiefenga/batonic/issues/40) · 轮询 Issue，核验 Owner、`batonic::implement` 和操作者权限，展示跳过原因。
- [#41](https://github.com/xiefenga/batonic/issues/41) · [#43](https://github.com/xiefenga/batonic/issues/43) · [#44](https://github.com/xiefenga/batonic/issues/44) · 渲染内置或全局编码 Prompt。启动真实 Coder，提示前保存会话，限制连续 Turn。根据关闭关联、作者、分支和 SHA 识别唯一 PR。

**验收** — 对一条已授权 Issue 轮询十次，只产生一个任务和一个经过测试的 PR。覆盖默认及非默认目标分支。结果有歧义时暂停，避免重复写入。

## M4 · GitHub 审查与返修

[评审与返修验证](review-validation.md)

- [#51](https://github.com/xiefenga/batonic/issues/51) · 让 Reviewer 审查指定 SHA，核对数字身份、正式结论、旧审批和已撤销审批，单独展示仓库的讨论解决要求。
- [#52](https://github.com/xiefenga/batonic/issues/52) · 并行跟踪 Checks、提交状态与 Actions，实现 `auto`、`required` 和 `disabled`。覆盖延迟创建、无 CI、代码失败及基础设施异常。
- [#53](https://github.com/xiefenga/batonic/issues/53) · [#54](https://github.com/xiefenga/batonic/issues/54) · [#55](https://github.com/xiefenga/batonic/issues/55) · 增加审查与返修 Prompt。恢复原 Coder，核验新提交，支持 `resume` 和 `fresh` 复审，默认最多自动返修三轮。
- [#56](https://github.com/xiefenga/batonic/issues/56) · [#57](https://github.com/xiefenga/batonic/issues/57) · [#58](https://github.com/xiefenga/batonic/issues/58) · 跟踪合并和 Issue 状态，验证安全清理及两类失败的联合返修。沙箱已验证真实测试失败和人工合并。

**验收** — 真实 Agent 在同一轮返修中处理审查和 CI 失败。核验重新批准、人工合并、Issue 状态和安全清理。通过后可在 GitHub 内部试用。

## M5 · GitLab 接入

- [x] [#67](https://github.com/xiefenga/batonic/issues/67)、[#68](https://github.com/xiefenga/batonic/issues/68)、[#69](https://github.com/xiefenga/batonic/issues/69)、[#70](https://github.com/xiefenga/batonic/issues/70) · 版本判定、项目注册、Issue 与 MR 关联、评审和流水线证据采集。已通过模拟测试。
- [x] [#74](https://github.com/xiefenga/batonic/issues/74)、[#76](https://github.com/xiefenga/batonic/issues/76) · 自举所需的身份隔离、中断恢复和独立托管裸仓库。
- [x] [#85](https://github.com/xiefenga/batonic/issues/85) · M5-7 · P0 · 反向代理下的可信来源、Git 远端与项目身份。 已用本地测试服务器验证。
- [x] [#86](https://github.com/xiefenga/batonic/issues/86) · M5-8 · P0 · 显式授权 HTTP、内网 IPv4 与自定义端口。已用本地测试服务器验证 Git 和 glab，真实环境验证仍待完成。
- [x] [#87](https://github.com/xiefenga/batonic/issues/87) · M5-9 · P1 · 项目级私有 CA、自签名证书与 IPv6。已使用本地测试服务器验证 REST、Git 和 glab，真实环境验证仍待完成。
- [x] [#71](https://github.com/xiefenga/batonic/issues/71) · 前台编码、MR 评审、CI、合并返修与人类合并后的清理已通过离线测试。
- [x] [#92](https://github.com/xiefenga/batonic/issues/92) · 紧凑格式的 GitLab 批准与撤销响应校验，以及结果不确定后的独立复审已通过离线测试。无 CI 验收验证了批准恢复。
- [x] [#94](https://github.com/xiefenga/batonic/issues/94) · 记录了[无 CI 的 GitLab CE 19.7 沙箱验收](gitlab-validation.md)，涵盖身份归属、分支保护、返修、人工合并与清理。
- [ ] [#72](https://github.com/xiefenga/batonic/issues/72) · 仍需验证真实 CI、合并结果流水线及版本受限功能，并重新运行专用 GitHub 沙箱回归测试。可并行推进 M6，完整验收前 M5 保持开放。

**验收** — 真实跑通 Issue、MR、阻塞讨论、返修、复审和人工合并。分别测试有无 CI，说明部署差异并回归 GitHub 场景。

## M6 · 全局 Daemon 与调度

- [x] [#83](https://github.com/xiefenga/batonic/issues/83) · 通过 `batonic status` 查看本机任务和运行快照。
- [x] [#95](https://github.com/xiefenga/batonic/issues/95) · 前台轮询已接入进程内调度器。按任务串行处理，在全局和项目限制内公平调度 GitHub 和 GitLab 运行。已完成[离线验证](polling.md)。
- [x] [#98](https://github.com/xiefenga/batonic/issues/98) · 每用户一个[前台 Daemon](polling.md#前台-daemon)，独立轮询明确启用的项目，停止时等待所有工作线程退出。已完成离线测试。
- [x] [#101](https://github.com/xiefenga/batonic/issues/101) · 按保留期和备份数限制轮转私有、脱敏的 [Daemon 诊断日志](polling.md#daemon-诊断)。已完成离线测试。
- [x] [#102](https://github.com/xiefenga/batonic/issues/102) · 通过限当前账户的[本机 IPC](polling.md#在线控制-daemon) 查询在线状态、项目启用情况和任务，并正常停止。停机后修改启用设置。

**验收** — macOS arm64 离线测试覆盖三个混合 GitHub 和 GitLab 项目。等待 CI 时释放名额，另外两个项目各占两个名额，达到全局四个的上限。单项目失败不影响其他项目。Linux 和 Windows 已交叉编译，仍需原生测试及真实环境验证。

## M7 · 可靠性与恢复

- [x] [#99](https://github.com/xiefenga/batonic/issues/99) · 显式重试尚未建立会话的 Coder 和 Reviewer 启动失败，校验任务版本和提交。
- [x] [#105](https://github.com/xiefenga/batonic/issues/105) · 崩溃或唤醒后核对未完成的领取操作、进程退出记录、指定会话、工作树和远端结果。
- [x] [#106](https://github.com/xiefenga/batonic/issues/106) · [#120](https://github.com/xiefenga/batonic/issues/120) · 授权失效或版本冲突时停止写入，核对结果不确定的写入，限制平台读取重试次数并与返修分开计数。
- [x] [#107](https://github.com/xiefenga/batonic/issues/107) · [#119](https://github.com/xiefenga/batonic/issues/119) · 持久化任务暂停、恢复和取消，安全回收进程树并显式重试返修会话启动。
- [x] [#125](https://github.com/xiefenga/batonic/issues/125) · [#122](https://github.com/xiefenga/batonic/issues/122) · 在只读任务概览中区分已记录的阶段和在线提示活动，显示任务控制与恢复诊断。
- [x] [#108](https://github.com/xiefenga/batonic/issues/108) · 重载经校验的配置，保留任务会话绑定，并应用脱敏日志保留期。
- [x] [#127](https://github.com/xiefenga/batonic/issues/127) · 在离线任务概览中显示可搜索的议题标题、当前提交的审核和 CI 进度，以及最近三条本地记录。
- [x] [#109](https://github.com/xiefenga/batonic/issues/109) · 显示有数量上限的执行历史和脱敏阻塞建议，完成两个平台的[八项离线恢复验证](polling.md#m7-离线恢复验证)。

**验收** — 在领取、编码、推送、创建 PR/MR、审查、CI、返修和合并前后注入故障。恢复时保留现场，不重复执行，结果不明则阻塞。

## M8 · 分发与首版发布

- [x] [#133](https://github.com/xiefenga/batonic/issues/133) · 减少[离线守护进程测试](decisions.md#离线守护进程测试性能分析)中重复的 Git 初始化（[#134](https://github.com/xiefenga/batonic/pull/134)）。
- [x] 已对比 Windows CI 耗时。配对的[基线](https://github.com/xiefenga/batonic/actions/runs/52548018688/job/162613179391) 与 [#134](https://github.com/xiefenga/batonic/actions/runs/52553104773/job/162613160502) 作业相隔两秒启动。守护进程测试分别耗时 407.637 s 和 317.585 s，作业总耗时分别为 817 s 和 794 s。运行波动使提速幅度无法保证。
- [x] [#135](https://github.com/xiefenga/batonic/issues/135) · 提供[用户级启动模板及离线生命周期测试](services.md)。
- [ ] 逐平台验证登录、睡眠和后台服务安装、IPC、系统凭据、空格路径、进程回收和重启恢复。
- [x] [#136](https://github.com/xiefenga/batonic/issues/136) · [构建 GoReleaser 快照并离线验证升级](distribution.md)。
- [ ] 在其余目标上原生验证安装和升级，并检查服务与数据库结构兼容性。
- [x] [#137](https://github.com/xiefenga/batonic/issues/137) · 完成[发布准备指南](readiness.md)并补充离线验收测试。
- [x] [#142](https://github.com/xiefenga/batonic/issues/142) · 记录 [2026-12-30 本地检查](readiness.md#2026-12-30-本地检查)的部分验收结果。
- [x] [#144](https://github.com/xiefenga/batonic/issues/144) · 记录 [Windows 与 WSL 2 离线证据](readiness.md#2026-12-30-windows-与-wsl-2)。仅授权在独立审核和 CI 通过并合并后发布 `v0.1.0-beta.1` 预览版。稳定版仍暂缓发布。
- [ ] [#140](https://github.com/xiefenga/batonic/issues/140) · 在三个操作系统上完成两个平台的原生与真实环境验收。继续暂停真实 GitLab CI 验证。

**验收** — 在 macOS、Windows、Linux 上对两个平台执行[验收场景](requirements.md)。稳定版发布前记录已验证版本和限制。
