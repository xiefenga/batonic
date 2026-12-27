# GitHub 注册与身份归属验证

[路线图](roadmap.md) · [项目注册](registration.md) · [English](../github-validation.md)

## Batonic 实测结果

2026-12-27，在 macOS arm64 上通过 CLI 复用两个已安装的 App，注册个人私有沙箱。每个角色的 App 密钥已存入系统钥匙串。重复注册返回同一项目 ID，SQLite 中只有一个项目和两个角色绑定。开发者原工作目录未改动。注册后没有启动轮询。

[可选测试](../../internal/platform/github/sandbox_test.go)使用 Batonic 的 Go GitHub 适配器、托管进程环境和工作树代码，复现了[此前独立进行的 PR #4 实验](decisions.md#私有沙箱实验)。Coder 创建沙箱 PR #5，随后修改两行文件中的第二行。再次只读复查确认了以下结果。

| 检查项 | 结果 |
|---|---|
| 仓库与身份 | 两个安装实例每次签发的令牌都仅限指定仓库。两个机器人的数字 ID 不同。 |
| Git 历史 | `git log --format=fuller` 显示两次提交均由人类所有者署名，Coder 机器人提交。默认 `git blame` 将两行归给同一位所有者，两行对应不同提交。 |
| 平台证据 | GitHub 正确关联了两个账号及预期邮箱。仓库活动独立证实 Coder 创建分支并推送后续修改，PR 也由同一机器人创建。沙箱身份检查通过。 |
| Reviewer | Reviewer 可读取仓库，对临时分支的推送预检返回 HTTP 403。 |
| 签名与限制 | 两次提交均未签名。默认分支返回 `protected: false`。分支规则 API 返回 HTTP 403。CLI 提示无法核实直接推送限制和仅允许人类合并的规则。 |

这是一次受控集成测试，未运行自动处理 Issue 的完整流程。组织审批、受保护目标分支拒绝机器人写入与合并、强制签名仍待验证。未修改保护规则。[#23](https://github.com/xiefenga/batonic/issues/23) 保持开放，跟踪剩余沙箱检查。

## 安全复现

使用名为 `batonic-…-sandbox` 的个人专用仓库和两个已注册的 GitHub App。根据核验过的注册信息设置以下环境变量。不要填入令牌或私钥。

- `BATONIC_SANDBOX_REPO` 和 `BATONIC_SANDBOX_REPOSITORY_ID` 分别指定仓库全名和数字 ID。
- `BATONIC_SANDBOX_OWNER_ID`、`BATONIC_SANDBOX_OWNER_NAME` 和 `BATONIC_SANDBOX_OWNER_EMAIL` 指定所有者与 Git 作者。使用所有者的 GitHub noreply 邮箱。
- `BATONIC_SANDBOX_CODER_APP_ID` 和 `BATONIC_SANDBOX_REVIEWER_APP_ID` 指定系统凭据库条目。

设置 `BATONIC_SANDBOX_MODE=create` 且不设置分支变量时，测试会创建随机分支，推送两次提交并保留打开的 PR。记下输出的分支名。如有中断，在任何新写入前先检查远端。设置 `BATONIC_SANDBOX_MODE=observe` 和 `BATONIC_SANDBOX_BRANCH` 可对该分支执行只读复查。

```sh
go test -count=1 -timeout 5m -v -run '^TestSandboxAttribution$' ./internal/platform/github
```

要验证两类令牌实际过期后的续签，设置 `BATONIC_SANDBOX_MODE=expiry` 并执行以下命令。耗时约一小时，不写入仓库数据。

```sh
go test -count=1 -timeout 70m -v -run '^TestSandboxExpiry$' ./internal/platform/github
```
