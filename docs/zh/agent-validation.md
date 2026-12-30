# ACP 适配器验证

[路线图](roadmap.md) · [执行生命周期](architecture.md#acp-执行生命周期) · [English](../agent-validation.md)

## 验证范围

2026-12-27 在 macOS arm64 上运行了可选的[适配器测试](../../internal/agent/adapter_test.go)。Batonic 的 Go ACP 客户端在临时工作目录中启动已安装的适配器进程，每个适配器使用独立的临时主目录。Codex、Claude Code 和 Pi 使用模拟凭据与本地 HTTP 模型服务。Antigravity 在空白主目录中使用本地回环端点，不提供凭据。未调用付费模型或使用平台账号。

| 适配器 | 会话验证 | 工具和设置 |
|---|---|---|
| Codex ACP 2.18.0，Codex CLI 0.180.0 | 声明支持 resume 和 load，实测 resume。 | 继承 `agent`。测试通过 `exec_command` 覆写文件并单独执行终端命令。在 `read-only` 下取消了额外权限请求。 |
| Claude Agent ACP 0.120.1，Agent SDK 0.3.355 | 声明支持 resume 和 load，实测 resume。 | 继承 `auto`。`Write` 与 `Bash` 创建了预期文件。在 `default` 下取消了额外写入请求。 |
| Pi ACP 0.0.36，Pi 1.11.0 | 恢复方式只声明支持 load，实测 load 与历史重放。 | 继承 `off`。`write` 和 `bash` 创建了预期文件。测试扩展调用了 `ctx.ui.confirm`，Batonic 取消了对应的权限请求。 |
| Antigravity CLI 1.6.4 | 声明支持 resume 和 load。 | 通过 `--cloud_code_endpoint` 指定本地测试服务后，`session/new` 返回 `-32000`（需要认证），本地服务未收到 HTTP 请求。会话恢复、提示、权限、工具和中断均待验证。 |

前三个适配器均在会话 A 中收到两轮提示，在另一进程的会话 B 中收到无关提示，随后在第三个进程中按 ID 恢复 A。本地 HTTP 模型服务确认下一次请求包含 A 的初始提示、后续提示和回答，且不含 B 的标记。未知 ID 与选项冲突都会阻止继续执行。冲突测试给 Codex 和 Claude Code 指定了不同的模式，给 Pi 指定了不支持的值。不同代理的模式名称含义各异。

测试还在模型请求抵达时中断当前轮次，并检查进程清理结果。文件测试直接读取生成的文件。工具调用来自固定的测试响应。真实模型行为、长会话压缩后的恢复及 Linux 和 Windows 上的适配器运行仍待验证。此前的[独立实验](decisions.md#已有实验及限制)单独记录。

## 复现方法

在仓库外安装上述版本，将适配器命令、Node.js、`codex` 和 `pi` 放入 `PATH`。请在可信环境中运行。临时主目录可以隔离设置，无法为可执行代码提供沙箱。

```sh
go test -count=1 -tags acpintegration -v -run TestAdapters ./internal/agent
```

缺少可执行文件时会跳过对应子测试，请逐项查看结果。常规测试使用辅助进程，无需安装适配器。

## Codex ACP

请在允许 Codex 沙箱运行的可信 macOS 或 Linux 主机上安装 Codex ACP 2.18.0、Codex CLI 0.180.0、curl 和支持 `worktree add --orphan` 的 Git。运行[角色探针](../../internal/agent/codex_integration_test.go)时，将 `BATONIC_TOOLS` 设为包含 Git 的绝对目录，并导出本地提交所需的 `GIT_AUTHOR_NAME`、`GIT_AUTHOR_EMAIL`、`GIT_COMMITTER_NAME` 和 `GIT_COMMITTER_EMAIL`。探针使用临时主目录、模拟模型凭据、本地模型和回环评审端点，不推送。Coder 以完全访问权限执行固定命令。

```sh
go test -count=1 -tags acpintegration -v -run '^TestCodexRoles$' ./internal/agent
```

2026-12-30 在 macOS arm64 上，新建和恢复的会话均报告预期的 ACP 模式。CLI 轮次记录确认两个角色的审批策略均为 `never`，Coder 不受限，Reviewer 的根目录只读且允许联网。Coder 两次都在关联工作树中完成提交并发出 POST。Reviewer 测试失败，外层沙箱在 shell 启动前拒绝了嵌套的 `sandbox-exec`。探针要求文件写入失败后成功发出 POST，评审的这两项操作均未验证。原有继承模式下的编辑和终端用例在此环境也失败。该探针未验证真实 GitHub 和 GitLab 评审提交、其他操作系统或真实模型。
