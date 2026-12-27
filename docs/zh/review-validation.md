# GitHub 评审与返修验证

[前台轮询](polling.md) · [路线图](roadmap.md) · [English](../review-validation.md)

## 沙箱受控实测

2026-12-27，Batonic 在 macOS arm64 上运行真实 Pi ACP 适配器，由本地模拟模型提供固定的 Shell 命令。前台轮询仅针对私有沙箱中的新 Issue。两个已注册 App 均保留原有权限，未修改工作流或分支保护。

| 步骤 | 沙箱 PR #11 的证据 |
|---|---|
| 实现 | Coder 为 Issue #10 创建一个包含两行测试文件的 PR。首次关联核验有歧义，后续只读复核确认关联，没有重复写入。 |
| 评审 | 独立 Reviewer 对首个提交正式请求修改，在第二行留下行内意见。 |
| 合并返修 | 仅供测试的 Go 构建覆盖文件只对该仓库和初始 SHA 将成功的 CI 观测替换为失败。调度时同时看到两类失败，按精确 ID 恢复原 Coder 会话，记录一轮返修。 |
| 回复 | 仓库活动证实新提交由 Coder 推送。Coder 修改第二行、测试文件并回复原评论。 |
| 复审 | 常规构建在新 SHA 的分离工作树中恢复原 Reviewer 会话。同一数字 ID 的 Reviewer 正式批准，原生检查通过，任务进入 `AwaitingMerge`。 |

SQLite 记录了四次运行，每次一轮提示，每个角色各有一个不同的会话，只消耗一轮返修。首次请求修改和后续批准对应不同提交。Reviewer 没有代码写权限。沙箱 PR 保持开放。

沙箱的原生工作流只报告操作者身份，两次提交都通过了该检查。模拟验证了联合调度和会话连续性，未验证真实失败作业的诊断或自主模型能力。正式命令和配置不提供注入 CI 结果的途径。

## 离线检查

```sh
go test -race -count=1 ./internal/workflow ./internal/platform/github ./internal/store ./internal/daemon
```

[联合返修测试](../../internal/daemon/review_acceptance_test.go)使用真实 SQLite 连接和工作树，模拟外部服务和代理，覆盖两种复审会话策略、CI 延迟、过期证据、批准后仍开放的讨论和返修上限。[合并测试](../../internal/daemon/terminal_test.go)覆盖 Issue 关闭或保持开放、PR 未合并即关闭和无法核验合并者的情况。[清理测试](../../internal/daemon/cleanup_test.go)覆盖存在未保存改动、非托管或不匹配的工作树，以及本地分支保留。

## 待验收

[#58](https://github.com/xiefenga/batonic/issues/58) 跟踪在合适的沙箱中结合真实代码测试失败与评审反馈、复审批准、人工合并、Issue 状态核验和合并后清理。内部试用暂未开始。[#23](https://github.com/xiefenga/batonic/issues/23) 单独跟踪组织审批和分支限制。
