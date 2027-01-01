# 当前用户登录启动

[English](../services.md) · [注册](registration.md) · [轮询](polling.md)

以下示例需要主动启用，直接运行前台命令。注册或启动后可能推送代码或发表审查。真实验证请使用专用测试账户和一次性仓库。离线测试未验证服务管理器安装和登录行为。

管理器独立于调用终端运行 `batonic daemon --supervised`。普通 `batonic daemon` 依附终端，没有重启策略。该参数不会安装服务或脱离终端。使用 `batonic daemon stop` 正常停止后进程成功退出。示例在 macOS 和 Linux 上请求失败后重启，间隔 30 秒，Windows 上每分钟重试一次，最多两次。五分钟内已有三次启动未记录正常停止时，受监管模式拒绝再次启动。前置检查受阻时成功退出以停止管理器重试。查看标准错误、管理器最后退出状态及私有日志，修复问题后待时间窗口结束再手动启动。`daemon.previous_shutdown_unrecorded` 仅表示缺少正常关闭记录。保留管理器提供的退出码或信号，不推测原因。

## 安装前

1. 注册、服务和 CLI 使用同一普通登录账户。核对 UID 和主目录（`id`、`$HOME`）或 SID 和配置目录（`whoami /user`、`$env:USERPROFILE`）。身份缺失或不一致就停止。不要用 sudo、root、SYSTEM、他人会话或其他用户可写的安装目录。使用真实私有目录（Unix 为 0700，Windows 仅当前用户可访问）、可信的固定二进制文件和绝对路径。不要在定义、参数或环境中写入密钥。
2. Unix 各控制终端都要导出与模板相同的绝对路径 `BATONIC_HOME`。Windows 示例要求各层均未设置该变量，使用 `%USERPROFILE%\.batonic`。检查登录 PATH 中的 Git、gh 或 glab、配置的 ACP 命令及运行时。PATH 只用可信绝对路径。管理器不加载 shell 配置。分别检查已解锁的登录钥匙串、会话 D-Bus 和已解锁的 Secret Service 密钥集，或 Windows 凭据管理器。
3. 检查已有作业、文件（含链接和覆盖配置）及 `batonic daemon status`。查询失败不能证明不存在。同一账户的所有状态路径共用一把轮询锁和一个 IPC 地址。不要删除锁或停止身份不明的进程。先解决冲突。按上方注册和轮询指南用 `batonic project enable "<absolute path>"` 启用至少一个可信工作目录，前台试运行 `batonic daemon`，安装前先停止。
4. 逐项审阅私有副本，替换所有示例路径（包括 PATH）。可执行文件与参数 `daemon` 和 `--supervised` 保持分离。拒绝控制字符、相对路径及含 PATH 分隔符的目录。不要依赖 shell、波浪号或变量替换。Unix 目标目录不存在时先创建。在目标目录用全新文件名存放编辑好的 0600 文件，设 `stage` 为其绝对路径。示例通过硬链接安装，避免替换。先检查目标是否已存在，包括悬空链接和目录。结果异常立即停止。链接成功后只解除暂存文件名的链接。

## macOS
[LaunchAgent](../services/io.batonic.daemon.plist) · XML 文本只转义一次（`&amp;`、`&lt;`、`&gt;`）。字符串内的空格无需引号。暂存文件不要用 .plist 后缀，以免被自动发现。使用当前图形登录域。安装前用 `launchctl print "$job"` 检查。bootstrap 会启动作业。

```sh
domain="gui/$(id -u)"
job="$domain/io.batonic.daemon"
file="${HOME:?}/Library/LaunchAgents/io.batonic.daemon.plist"
plutil -lint "$stage" &&
  test -f "$stage" && test ! -L "$stage" && test ! -e "$file" && test ! -L "$file" &&
  ln "$stage" "$file" && unlink "$stage" &&
  launchctl bootstrap "$domain" "$file"
launchctl print "$job"
```

正常退出后用 `launchctl kickstart "$job"` 重启。退出后如要移除，执行 `launchctl bootout "$job"`，确认卸载后仅解除已核对的 plist 文件链接。

## Linux
[systemd 用户单元](../services/batonic.service) · 使用下方默认用户配置目录或实际 XDG 配置目录。检查 `systemctl --user cat batonic.service` 和 `loginctl show-user "$(id -un)" -p Linger`。仅登录运行时避免启用 lingering。按示例使用双引号，两种指令中的百分号均写两次，示例路径禁止美元符号、反斜杠和双引号。暂存文件名为 `batonic-preview.service`。

```sh
file="${XDG_CONFIG_HOME:-${HOME:?}/.config}/systemd/user/batonic.service"
systemd-analyze --user verify "$stage" &&
  test -f "$stage" && test ! -L "$stage" && test ! -e "$file" && test ! -L "$file" &&
  ln "$stage" "$file" && unlink "$stage" &&
  systemctl --user daemon-reload && systemctl --user enable --now batonic.service
systemctl --user status batonic.service
journalctl --user -u batonic.service -n 30
```

正常退出后用 `systemctl --user start batonic.service` 重启。退出后如要移除，执行 `systemctl --user disable batonic.service`，解除已核对单元文件的链接，再运行 `systemctl --user daemon-reload`。

## Windows
[PowerShell 任务](../services/register-task.ps1) · 在已审阅的脚本目录使用非提权交互式 PowerShell。将 batonic.exe 放入 LocalAppData 下的 `Tools & Agents`。脚本将原始路径与参数分开传递，拒绝百分号展开，登录触发和执行使用同一 SID。启用前在任务计划程序检查旧任务和操作。逐行执行，出错即停。

```powershell
$name = 'Batonic-' + [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
.\register-task.ps1
.\register-task.ps1 -Install
Start-ScheduledTask -TaskPath '\' -TaskName $name
Get-ScheduledTask -TaskPath '\' -TaskName $name
Get-ScheduledTaskInfo -TaskPath '\' -TaskName $name
```

正常退出后再次执行 Start-ScheduledTask。退出后如要移除，核对操作和 SID，再执行 `Unregister-ScheduledTask -TaskPath '\' -TaskName $name`。策略阻止注册时继续使用前台模式。

## 手动验证与回退

- 各平台分别主动验证。核对管理器 PID 或操作、账户、二进制、状态目录和 `batonic daemon projects`。检查 `batonic daemon status`、`batonic daemon tasks` 和状态目录中的私有 `logs/`。仅有 IPC 响应无法确定所属作业。确认每个启用项目只有一个工作线程，且能访问临时凭据。在测试账户中锁定凭据库，确认安全失败且不回退，解锁后重试。出现 `daemon.poll_failed` 时核查项目 ID、工作目录、登录 PATH、凭据会话和网络。不要分享原始日志或环境转储。
- 睡眠唤醒后再注销并重新登录。确认轮询恢复、只有一个实例、无重复工作和残留 Agent，凭据库可用。记录系统、版本和脱敏结果。重启、升级或移除前先等任务空闲，核实归属，执行 `batonic daemon stop`，等待管理器显示退出、子进程清理且实时状态不可用。停止响应是异步确认。结果不一致先排查。
- 升级时私下备份停止后的状态（含 SQLite 附属文件）、定义和旧二进制。按上文移除启动项，在原路径安装已验证的新版本，重新设置并检查。失败时移除新注册，保留失败现场，用兼容状态恢复旧二进制和定义。不要直接降级迁移后的数据库或重放过期工作。卸载时保留状态、工作树和凭据，确认下次登录不再启动。

## 离线证据

现有[原生平台矩阵](../../.github/workflows/ci.yml)运行 `go test ./...` 并对构建的 CLI 做冒烟测试。保持真实环境测试开关未设置，在仓库根目录复现以下检查。

```sh
go test ./internal/cli ./internal/ipc ./internal/agent ./internal/credential ./internal/daemon -count=1 -run '^(TestServiceLifecycle|TestDaemonCommands|TestLifecycle|TestCancelWaitsForDescendant|TestStoreErrors|TestProcessRecovery)$'
```

[生命周期测试](../../internal/cli/service_test.go)把 CLI 测试程序复制到含空格路径，使用隔离状态、缺失的工作目录、私有 IPC 和模拟锁运行两轮命令。[命令测试](../../internal/cli/daemon_test.go)覆盖竞争和脱敏。另有[原生 IPC](../../internal/ipc/ipc_test.go)、[子孙进程清理](../../internal/agent/server_test.go)、[模拟凭据故障](../../internal/credential/key_test.go)和[重启恢复](../../internal/daemon/process_recovery_test.go)测试。生产账户锁和管理器行为仍需手动验证。
