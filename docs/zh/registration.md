# 注册可信项目

[首页](../../README.md) · [配置](architecture.md) · [English](../registration.md)

注册命令检查本地工作目录、验证所选身份，并保存本机绑定。它不会启动轮询、运行 Agent 或执行合并。只注册你信任的仓库，后续自动化可能在你的计算机上执行项目指令。

新注册的 GitHub 和 GitLab 项目默认不启用 [Daemon 轮询](polling.md#前台-daemon)。重新注册和令牌轮换会保留启用状态。请在轮换凭据前先停止 Daemon，让运行中的任务使用当前绑定完成清理。

## 选择项目身份

在可信工作树中选择一条命令。先配置 Git 作者姓名和邮箱。GitHub.com 可识别 HTTPS 和 SSH 地址，GitLab.com 使用 HTTPS。自托管 GitLab 必须明确提供可信的 `--host`。受管推送不使用 SSH 密钥。

```sh
batonic project register .
batonic project register . --identity personal
batonic project register . --identity single-bot --owner alex
batonic project register . --identity dual-bot --owner alex
batonic project register . --host https://gitlab.example.com --identity personal
```

- `personal` 是新项目的默认模式。先用 `gh auth login` 或 `glab auth login` 登录对应主机。GitHub 需要仓库推送权限，GitLab 至少需要 Developer 和可用的 API 与 Git 写权限。个人登录可能有其他仓库的写入权、合并权或绕过保护的权限。轮询前核对账户和分支保护。若 CLI 无法为指定主机返回令牌，先修复登录，不会改用环境令牌或其他账户。
- `single-bot` 只注册 Coder。GitHub 按下文创建一个 App 或用 `--coder-app` 复用。GitLab 通过标准输入提供一行 Coder 项目令牌。平台允许时 Owner 可亲自评审机器人的变更。
- `dual-bot` 按下文配置两个身份。原有注册升级、重启和重新注册后保持原模式。新项目仅提供 App 参数或使用旧的 `register-gitlab` 命令时默认双机器人。禁止混用个人和机器人凭据。身份、仓库或作者变化时请恢复原绑定。

人类 Owner 始终是 Git 作者。登记的 Coder 负责提交、推送、创建 PR/MR 和返修。前两种模式使用独立的本地 Reviewer，状态和历史中的本地通过不构成平台批准。请在平台上合并。下文的两个机器人和可选 Merger 配置适用于双机器人。

## 分平台沙箱检查（新模式尚未实测）

1. 在独立 GitHub 沙箱逐一检查三种模式。核对首次提交和修复的 `git log --format=fuller`、默认 `git blame`、关联账户、活动中的实际推送者和 PR 作者。另建同作者的无关 PR，确认不会认领。
2. 在独立 GitLab 项目重复检查，核对项目事件、MR 作者、目标保护、代理和 CA。两平台均应模拟账户切换、CI 失败、重启和新头提交。核对每轮仅修复一次、本地评审无平台写入、双机器人仍需原生结论。旧沙箱记录不能验证新模式。

## 准备工作

- 安装 Git、`gh` 和已配置的 ACP 命令，并加入 PATH。两个角色默认使用 `codex-acp`。轮询前先检查 [Coder 的完全访问权限并登录 Reviewer](polling.md#codex-acp)。CLI 检查可执行文件是否存在，不会启动代理。
- 工作目录应恰好配置一个 GitHub.com 远端。可识别 HTTPS 和 Git SSH 地址。拉取和推送必须指向同一仓库。移除 URL 中的凭据，核对生效的 Git 作者姓名和邮箱。
- 解锁[系统凭据库](decisions.md)。组织项目也要使用个人 GitHub 登录名作为所有者，两个 App 都必须归该账号所有。

## 注册与继续

```sh
batonic project register ./checkout --identity dual-bot --owner alex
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

## 注册 GitLab 项目

请安装 Git、`glab` 和 ACP 适配器。注册和轮换令牌不会启动代理。检查保护规则后可手动执行[前台轮询](polling.md)。[GitLab 沙箱验收](gitlab-validation.md)已验证 HTTPS 反向代理后的注册与令牌轮换。

1. 在可信的工作目录中配置人类作者的 Git 姓名和邮箱。只配置一个不含凭据的远端（默认使用 HTTPS），拉取和推送地址必须一致。支持嵌套群组。显式指定可信的主机地址，末尾不加斜杠。
2. 创建两个 Developer 角色的[项目访问令牌](https://docs.gitlab.com/user/project/settings/project_access_tokens/)。以用户名 `alex` 为例，`alex Batonic Coder` 需要 `api` 和 `write_repository`，`alex Batonic Reviewer` 需要 `api` 和 `read_repository`。不要给 Reviewer 添加 `write_repository`。
3. 解锁系统凭据库。从密钥管理器通过管道向以下命令传入两个令牌，每行一个，Coder 在前。避免在命令参数、配置文件和远端 URL 中写入令牌。

```sh
batonic project register-gitlab ./checkout --host https://gitlab.example.com --owner alex
```

注册时通过 GitLab REST 验证两个令牌。请查看警告，确认两个机器人都无法直接推送到目标分支或合并到该分支。另行检查推送规则和审批策略。即使没有 `write_repository`，`api` 权限仍可能允许写入代码。

在 GitLab 轮换令牌后，用两个当前令牌重新运行命令。项目、所有者、机器人身份和 Git 作者必须保持一致。Batonic 在系统凭据库中分别保存新凭据，再在 SQLite 中同时切换两个引用。新建同名机器人会改变数字 ID，无法通过验证。

### 通过 HTTPS 反向代理注册

默认情况下，GitLab 公布的克隆地址必须与可信来源和完整项目路径一致。如果代理后的 GitLab 公布内部地址（例如 `http://gitlab:8080/team/sub/demo.git`），可在首次注册时使用以下选项。仍须按上文通过管道传入两行令牌。

```sh
batonic project register-gitlab ./proxy --owner alex --host https://git.example.org --allow-advertised-origin-mismatch
```

此选项只允许公布地址的协议、主机或端口不同。Batonic 不访问该内部地址，也不跟随重定向。`--allow-advertised-origin-mismatch` 仅调整克隆地址的元数据检查。如果 `--host` 使用 HTTP，仍须单独指定 `--allow-http`。拉取和推送都必须使用 `--host` 指定的来源和相同的完整路径（含所有子群组）。地址中不得含有凭据、查询参数、片段或编码的路径分隔符。

Batonic 按项目保存此设置。重启、令牌轮换和角色启动时沿用原设置，轮换时可省略该选项。已有注册默认保持严格检查，轮换不能放宽限制。项目配置无法开启此选项。

### 内网主机与 HTTP 授权

可使用小写 DNS 名称（包括单标签名称）、点分十进制 IPv4 地址或方括号内的 IPv6 地址，可选端口范围为 1 到 65535，例如 `https://gitlab:8443`。请勿在端口前补零。拉取和推送地址的协议、主机、显式端口和完整项目路径必须一致。

如果注册的 HTTPS 来源使用末尾带点的完整域名（例如 `https://gitlab.example.`），请在拉取和推送地址中保留这个点，轮换令牌时也要在 `--host` 中保留它。

**HTTP 无法验证服务器身份，会明文传输令牌和代码。** 仅在愿意为该项目承担风险时，才使用以下命令并按上文通过管道传入令牌。Batonic 在发送令牌前发出警告。内网地址、仓库配置、公布的克隆地址和重定向均不能授权 HTTP。

```sh
batonic project register-gitlab ./lab --owner alex --host http://192.0.2.10:8080 --allow-http
```

授权仅适用于已注册的项目和来源，重启后仍有效。轮换 HTTP 项目的令牌时，请再次指定 `--allow-http`。轮换不能更改来源。HTTPS 不接受该选项。反向代理选项单独控制公布地址的检查。

角色启动时，Git 按来源和路径匹配凭据。每个角色的 glab 使用独立的本机回环接口，仅向已注册来源发送项目令牌。REST、Git 和 glab 均拒绝重定向。本地测试服务和模拟令牌覆盖了拒绝重定向的场景。沙箱验收确认凭据未发往公布的 HTTP 来源。

### IPv6 与项目证书信任

IPv6 地址请使用小写压缩形式，例如 `[2001:db8::1]`。Batonic 拒绝其他等价写法、带区域标识的地址和 IPv4 映射地址。请在 Git 地址和 `--host` 中保留相同的方括号和端口。

HTTPS 默认使用系统信任。若要为此项目指定企业 CA 或显式信任自签名服务器证书，请按上文通过管道传入令牌，并使用以下命令。

```sh
batonic project register-gitlab ./corp --owner alex --host 'https://[2001:db8::1]:8443' --ca-file /etc/company/gitlab.pem
```

请使用检出目录之外的绝对路径，指向不超过 1 MiB 的普通 PEM 文件。文件只能包含有效证书，不能包含私钥，也不能是符号链接或硬链接。在 Unix 上，组和其他用户不得有写权限。HTTP 禁止使用 `--ca-file`。请移除仓库中的 TLS 覆盖设置和远端代理设置。

Batonic 将证书副本随项目保存，仅供该项目的 REST、Git 和 glab 使用。重启或轮换令牌时不会重新读取原文件。轮换时可省略 `--ca-file`，也可提供内容相同的文件，不能更改信任设置。证书必须在有效期内，且服务器证书必须匹配 DNS 名称或 IP 地址。验证失败时，请检查证书链、名称和有效期，保持 TLS 验证开启。

前台轮询期间，Git 通过专用远端助手和该角色的本机回环代理访问仓库。助手要求来源和仓库路径与注册信息完全一致，可选用 `.git` 后缀和末尾斜杠。子路径下的其他仓库或将省略的端口改为显式 `:443` 均无法通过检查。使用 HTTPS 时，代理按配置使用项目或系统信任根验证 Git 智能 HTTP 请求。注册前请移除仓库中的 `insteadOf` 和 `pushInsteadOf` 规则。

## 可选的 Merger 注册

默认仍由人类合并。此命令为守护进程注册凭据，不会启用合并、启动轮询或增加合并触发器。请指定已注册的工作目录根路径，通过标准输入从可信的密钥管理器或工作目录外的受保护文件读取凭据。不要将凭据放入命令参数、环境变量或项目配置。

GitHub 需要由已注册的所有者创建独立 App，仅选择目标仓库。授予元数据和拉取请求读取权限、内容写入权限。请将示例中的 App ID 替换为实际数字 ID。

```sh
batonic project register-merger ./checkout --app-id 12345 < "$HOME/.private/merger.pem"
```

GitLab 需要 HTTPS 和独立的 Developer 项目访问令牌，仅授予 `api` 范围。项目机器人显示名使用 `{username} Batonic Merger`。

```sh
batonic project register-merger ./checkout < "$HOME/.private/merger.token"
```

本地注册命令先核验身份，再将凭据写入系统凭据库。SQLite 只保存 ID 和凭据代次。轮换时使用同一身份重复执行命令。更换身份前先核对待确认或已入队的请求。禁止直接推送到目标分支及绕过保护规则。Coder 和 Reviewer 仍不得合并。若平台无法核实目标规则、队列或合并方式，请在平台上手动合并。
