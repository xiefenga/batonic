# Offline distribution and upgrades

[简体中文](zh/distribution.md) · [Per-user startup](services.md) · [Roadmap](roadmap.md)

## Build a snapshot pair

Use the [pinned GoReleaser](../.goreleaser-version) 2.20.7 and [configuration](../.goreleaser.yaml). Targets are macOS (`darwin`), Linux and Windows, each on amd64 and arm64. Each ZIP contains one CLI/daemon executable, LICENSE and README.md at the root. These local snapshots are unsigned. There is no publication step.

From the trusted repository root use a clean POSIX shell with an absolute trusted PATH, an absolute temporary directory, Go 1.25+ with dependencies already cached, and no credentials or live test switches. Set `GR` to the absolute path of the verified tool. Run this block in a fresh shell. The two labels simulate upgrades of the same source. For a separate build set `BATONIC_REVISION` to a short lowercase hex revision of the clean source. The version is `0.0.0-snapshot-<label>`. The copy omits Git metadata, so the label is supplied by the builder. Timestamps can vary.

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

## Check before installing

Keep each `dist` directory separate. Verify the source and obtain a trusted `checksums.txt` independently of any transferred ZIP. A checksum detects corruption but cannot authenticate its own source. In the corresponding directory run `shasum -a 256 -c checksums.txt` on macOS or `sha256sum -c checksums.txt` on Linux. On Windows compare `(Get-FileHash -Algorithm SHA256 -LiteralPath "$zip").Hash` with the exact filename's digest, ignoring hex case. Stop on any mismatch, missing entry or duplicate.

Select `batonic_<version>_<os>_<arch>.zip` for the host. Inspect the three names and reject links or nested paths. Extract to a new private directory with `unzip "$zip" -d "$stage"` or PowerShell `Expand-Archive -LiteralPath "$zip" -DestinationPath "$stage"`. Keep OS security checks enabled. Discard the temporary build directory after verification when no longer needed.

## Install and replace

1. Use the same ordinary login and private physical directories as [per-user startup](services.md). Choose a stable absolute path separate from state. For a new installation with an absent destination, use `install -m 700 "$stage/batonic" "$bin/batonic"` or `Copy-Item -LiteralPath "$stage\batonic.exe" -Destination "$bin\batonic.exe"` in a user-only directory. Quote paths even for names like `Tools & Agents`. Run `"$bin/batonic" version` and `"$bin/batonic" help` or `& "$bin\batonic.exe" version` and `& "$bin\batonic.exe" help`. Expect the same snapshot version in both. Plain Go builds keep `batonic dev` and the original help.
2. Before upgrading or uninstalling, quiesce work and confirm the account, state path, executable and manager. Use the old CLI to run `batonic daemon status`, then `batonic daemon stop` for the identified running daemon. Wait for process and child exit and loss of live status. Acknowledgement alone is insufficient. Resolve ambiguous ownership or errors before proceeding. Save the startup definition and remove automatic startup as described in the service guide.
3. Privately back up the stopped state directory including SQLite sidecars and configuration. Preserve worktrees and credential store entries. Move the old executable to an unused sibling backup path. Install and verify the new binary as in step 1. Restore startup only after checking schema compatibility. Confirm service ownership, projects and tasks after restart. Polling may trigger remote writes.
4. To roll back, repeat the stop procedure, retain failed state and move the replacement aside. Restore the saved binary and verify its version. A newer schema may be unreadable by the older binary. Use only compatible state and reconcile remote changes and pending actions before restoring startup. If uncertain, stay stopped. Never replay a stale backup blindly.
5. To uninstall after step 2, remove only the reviewed executable and any unwanted binary backups. Verify no automatic restart at next login. Leave data, worktrees and credentials intact.

## Evidence

Normal Go tests check the package configuration and CLI offline. The [optional test](../cmd/batonic/distribution_test.go) executes trusted binaries. With Go 1.27.5 on macOS arm64 it checked both sets of six SHA-256 digests, ZIP contents, embedded version strings and Go target metadata. It installed, upgraded, restored and removed the native binary under a temporary `Tools & Agents` directory and checked help and version at each installed stage.

For [#139](https://github.com/xiefenga/batonic/pull/139) at `98d8f8e`, the operator used GoReleaser 2.20.7 and verified all 12 ZIP digests and `TestSnapshotUpgrade`. In a network-disabled Debian bookworm-slim container on Docker arm64, Linux arm64 and emulated amd64 passed install, replacement, rollback and removal with help and version checks at each installed stage. This was a container smoke test only. Native checks outside macOS arm64, service integration, credential access, schema compatibility and live upgrades remain open in [#140](https://github.com/xiefenga/batonic/issues/140).
