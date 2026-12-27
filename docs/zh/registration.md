# 注册可信的 GitHub 项目

[首页](../../README.md) · [配置](architecture.md) · [English](../registration.md)

注册命令检查本地工作目录、验证两个 GitHub App，并保存本机绑定。它不会启动轮询、运行 Agent 或执行合并。只注册你信任的仓库，后续自动化可能在你的计算机上执行项目指令。

## 准备工作

- 安装 Git、`gh` 和已配置的 ACP 命令，并加入 PATH。两个角色默认使用 `codex-acp`。CLI 检查可执行文件是否存在，不会启动代理。
- 工作目录应恰好配置一个 GitHub.com 远端。可识别 HTTPS 和 Git SSH 地址。拉取和推送必须指向同一仓库。移除 URL 中的凭据，核对生效的 Git 作者姓名和邮箱。
- 解锁[系统凭据库](decisions.md)。组织项目也要使用个人 GitHub 登录名作为所有者，两个 App 都必须归该账号所有。

## 注册与继续

```sh
batonic project register ./checkout --owner alex
```

1. 在同一台机器上打开一次性本地链接，保留建议的 Coder 名称。如有重名，重试时用 `--app-suffix` 添加最多八个字母或数字。回环地址上的表单十分钟后失效，请勿分享链接。
2. 记下输出的 App ID。安装时选择 **Only select repositories**，指定目标仓库。根据提示用已保存的 ID 重新执行命令。对 Reviewer 重复操作。注册未完成时，省略已保存的 ID 可能会重新创建 App。
3. 如果 Batonic 已保存两把密钥，可直接提供两个 ID。把示例数字替换为自己的 ID。

```sh
batonic project register ./checkout --owner alex --coder-app 123 --reviewer-app 456
```

默认创建私有 App。若仓库不属于个人账号，可复用已授权的 App，或用 `--public-apps` 明确选择公开 App。其他账号也可以安装公开 App。若组织要求管理员批准，请等待批准后携带两个 ID 重试。Reviewer 保持代码只读权限。

## 注册后

命令向 stdout 输出本地项目 ID，向 stderr 输出操作提示和警告。若 Batonic 无法核实目标分支规则或绕过权限，请单独检查。注册成功不能证明只有人类可以合并。

默认目录为 `~/.batonic`，可用绝对路径 `BATONIC_HOME` 覆盖。SQLite 在 `batonic.db` 中保存路径、身份信息和凭据引用。App 密钥保存在系统凭据库。代理命令只在全局目录的 `config.yaml` 中定义，项目可在 `projects/<project-id>/config.yaml` 选择已注册代理。Batonic 忽略仓库内的配置。

对同一路径再次执行命令可复核原有注册。如所有者、远端、Git 作者或 App 绑定变化，需先核实原因。发生冲突时保留原有绑定。
