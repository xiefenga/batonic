# 离线分发与升级

[English](../distribution.md) · [当前用户登录启动](services.md) · [路线图](roadmap.md)

## 构建两组快照

使用[固定版本的 GoReleaser](../../.goreleaser-version) 2.20.7 和[配置文件](../../.goreleaser.yaml)。构建目标为 macOS（`darwin`）、Linux 和 Windows，每个平台覆盖 amd64 和 arm64。每个 ZIP 的根目录包含 CLI 与守护进程共用的可执行文件、LICENSE 和 README.md。快照仅供本地使用，未经签名，无发布步骤。

在可信仓库根目录使用干净的 POSIX shell。PATH 只包含可信绝对路径，临时目录也使用绝对路径。准备 Go 1.25 或更高版本，提前缓存依赖，不传入凭据或在线测试开关。将 `GR` 设为已验证工具的绝对路径。在新 shell 中执行以下命令。两个标签用同一份源码模拟升级。单独构建时可将 `BATONIC_REVISION` 设为干净源码对应的小写十六进制短提交号。版本为 `0.0.0-snapshot-<label>`。源码副本不含 Git 元数据，标签由构建者提供。时间戳可能不同。

```sh
set -eu
work=$(mktemp -d)
mkdir "$work/home" "$work/tmp"
modcache=$(go env GOMODCACHE)
for label in local1 local2; do
  mkdir "$work/$label"
  cp -R .goreleaser.yaml cmd internal go.mod go.sum README.md LICENSE "$work/$label/"
  (
    cd "$work/$label"
    run_snapshot_tool() {
      env -i HOME="$work/home" TMPDIR="$work/tmp" PATH="$PATH" \
        GOMODCACHE="$modcache" GOCACHE="$work/cache" GOPROXY=off \
        BATONIC_REVISION="$label" "$GR" "$@"
    }
    run_snapshot_tool --version | grep -E '^GitVersion: +2\.20\.7$'
    run_snapshot_tool check
    run_snapshot_tool release --snapshot --skip=publish
  )
done
BATONIC_TEST_SNAPSHOTS="$work" go test -count=1 ./cmd/batonic -run '^TestSnapshotUpgrade$' -v
printf '%s\n' "$work"
```

## 安装前检查

分别保存两组 `dist` 目录。验证来源，通过独立于 ZIP 传输的可信渠道获得 `checksums.txt`。校验和能发现损坏，无法证明自身来源。在对应目录中，macOS 运行 `shasum -a 256 -c checksums.txt`，Linux 运行 `sha256sum -c checksums.txt`。Windows 将 `(Get-FileHash -Algorithm SHA256 -LiteralPath "$zip").Hash` 与文件名完全匹配的摘要比较，忽略十六进制大小写。遇到不匹配、缺失或重复条目立即停止。

选择适合本机的 `batonic_<version>_<os>_<arch>.zip`。检查三个文件名，拒绝链接和嵌套路径。用 `unzip "$zip" -d "$stage"` 或 PowerShell 的 `Expand-Archive -LiteralPath "$zip" -DestinationPath "$stage"` 解压到新的私有目录。保留系统安全检查。验证结束且无需保留时清理临时构建目录。

## 安装与替换

1. 使用[当前用户登录启动](services.md)所述的同一普通账户和私有实体目录。选择独立于状态目录的稳定绝对路径。首次安装时确保目标不存在，在仅本人可写的目录中运行 `install -m 700 "$stage/batonic" "$bin/batonic"` 或 `Copy-Item -LiteralPath "$stage\batonic.exe" -Destination "$bin\batonic.exe"`。对 `Tools & Agents` 等路径使用引号。运行 `"$bin/batonic" version` 和 `"$bin/batonic" help`，或 `& "$bin\batonic.exe" version` 和 `& "$bin\batonic.exe" help`。两者应显示相同快照版本。普通 Go 构建保留 `batonic dev` 和原帮助文本。
2. 升级或卸载前暂停工作，确认账户、状态路径、程序和服务管理器。用旧版 CLI 运行 `batonic daemon status`，确认进程身份后用 `batonic daemon stop` 停止运行中的守护进程。等待主进程和子进程退出，确认实时状态消失。仅收到停止应答还不够。先解决归属不明或报错问题。保存启动定义，按服务指南移除自动启动。
3. 停止后私密备份状态目录，包括 SQLite 辅助文件和配置。保留工作树与凭据存储条目。将旧程序移至同目录未占用的备份路径。按第 1 步安装并验证新程序。确认数据库结构兼容后再恢复启动，重启后检查服务归属、项目与任务。轮询可能触发远端写入。
4. 回滚时重复停止流程，保留失败现场并移开新程序。恢复备份的旧程序并检查版本。旧版可能无法读取升级后的数据库。仅使用兼容状态，在恢复启动前核对远端变化与待执行操作。无法确认时保持停止，切勿盲目重放过期备份。
5. 卸载时完成第 2 步后，仅移除已核对的程序和不再需要的程序备份。确认下次登录不会自动重启。保留数据、工作树和凭据。

## 验证记录

常规 Go 测试离线检查打包配置与 CLI。[可选测试](../../cmd/batonic/distribution_test.go)会执行可信程序。在 macOS arm64 上使用 Go 1.27.5 验证了两组各六个包的 SHA-256 摘要、ZIP 内容、内嵌版本字符串和 Go 构建目标元数据。在临时 `Tools & Agents` 目录安装、升级、回滚并卸载本机程序，每次安装或恢复后检查帮助与版本。

操作员在 [#139](https://github.com/xiefenga/batonic/pull/139) 的 `98d8f8e` 上使用 GoReleaser 2.20.7，核对全部 12 个 ZIP 摘要并通过 `TestSnapshotUpgrade`。在 Docker arm64 的断网 Debian bookworm-slim 容器中，Linux arm64 和模拟运行的 amd64 完成安装、替换、回滚和卸载，每次安装或恢复后检查帮助与版本。这仅是容器冒烟测试。除 macOS arm64 外的原生安装验证、服务集成、凭据访问、数据库结构兼容性和实际环境升级仍由 [#140](https://github.com/xiefenga/batonic/issues/140) 跟踪。
