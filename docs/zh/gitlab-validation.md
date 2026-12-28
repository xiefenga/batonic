# GitLab 沙箱验证

[无 CI 验收](https://github.com/xiefenga/batonic/issues/94)使用 GitLab CE 19.7 上的个人私有项目。Auto DevOps 已关闭，CI 已禁用，GitLab 未创建任何流水线，也未配置 Runner。[离线前台测试](polling.md)使用本地测试服务与模拟令牌。流水线及合并返修场景仅有离线测试覆盖。

## 注册与权限

可信来源是 HTTPS 反向代理。GitLab 公布的 HTTP 克隆来源与之不同。用户明确同意该差异后，注册成功。Batonic 未向公布的地址发送凭据。

两个不同的项目机器人均为 Developer，各自使用独立令牌。Coder 拥有 `api` 和 `write_repository`，Reviewer 拥有 `api` 和 `read_repository`。轮换后两个旧令牌均已撤销，两个机器人的数字 ID 和注册记录保持不变。

受保护的 `main` 禁止直接推送和强制推送，合并至少需要 Maintainer 角色。两个令牌的 `api` 权限仍然较宽。仅凭角色门槛无法确认平台强制仅允许人类合并。

## 实际流程

1. Batonic 跳过了缺少触发标签的 Issue。确认已指派给所有者且满足标签条件后，Batonic 接受了触发请求。
2. Coder 推送首次提交并创建草稿 MR。独立的 Reviewer 提出一条阻塞性行内意见。Coder 在同一会话中推送修复并在原讨论中回复，随后 Reviewer 解决了该讨论。
3. 两次推送事件的操作者和 MR 作者的数字 ID 均与 Coder 一致。GitLab 在两次提交中均关联了人类作者与机器人提交者。默认 `git blame` 将代码归于人类作者。
4. GitLab 已显示首次带 SHA 校验的批准，但代理返回 HTTP 409。Batonic 因结果不确定而阻塞任务。[#92](https://github.com/xiefenga/batonic/issues/92) 修复后，显式发起的新评审先撤回机器人批准，确认批准已消失，再取得绑定返修后头提交 SHA 的新批准。下一次轮询验证了批准回执。
5. 所有者在浏览器中合并，保留了两次提交。Batonic 未自动合并。Issue 已关闭，两个托管工作树均已移除。

## 待验证项

真实测试仍需显式启用。[#72](https://github.com/xiefenga/batonic/issues/72) 保持开放，继续跟踪以下项目。

- **真实 CI** — 验证分支和 MR 流水线，以及将 CI 失败与评审问题合并到同一次返修的流程。
- **合并结果** — 核实真实合并结果流水线对应当前源分支提交。
- **版本与部署** — 在支持相关功能的部署上验证变更请求、批准规则和仅允许人类合并的限制。
- **GitHub 回归** — 使用 Batonic 自身开发的 #71 和 #92 对应 PR 经历了返修、独立评审、七项检查通过、委托浏览器合并及清理。仍需重新运行[专用 GitHub 沙箱](github-validation.md)验证。
