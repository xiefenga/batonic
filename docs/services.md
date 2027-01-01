# Per-user startup

[简体中文](zh/services.md) · [Registration](registration.md) · [Polling](polling.md)

These opt-in examples launch the foreground command directly. Registration or start can lead to pushes and reviews. Use a dedicated test login and disposable repositories for live checks. No manager installation or login behavior has been verified by these offline tests.

The manager runs `batonic daemon --supervised` independently of the invoking terminal. Plain `batonic daemon` stays attached and has no restart policy. The flag does not install or detach a service. A graceful `batonic daemon stop` exits successfully. The templates request failure restarts with a 30-second throttle on macOS and Linux or two one-minute retries on Windows. After three starts without recorded stops within five minutes, supervised startup declines another attempt. A blocked preflight exits successfully to stop manager retries. Check stderr, the manager's last exit status and private logs, correct the failure and restart manually after the window. `daemon.previous_shutdown_unrecorded` means only that no clean shutdown was recorded. Retain available manager exit codes or signals without guessing the cause.

## Before installation

1. Use the same ordinary login for registration, service and CLI. Check UID and home (`id`, `$HOME`) or SID and profile (`whoami /user`, `$env:USERPROFILE`). Stop on missing or mixed identities. Never use sudo, root, SYSTEM, another user's session or a shared writable install. Use physical, private directories (0700 on Unix, user-only ACL on Windows), a trusted stable binary and absolute paths. Keep secrets out of definitions, arguments and environment.
2. On Unix export the same absolute `BATONIC_HOME` as the template in every controlling shell. On Windows this example requires it unset everywhere and uses `%USERPROFILE%\.batonic`. Check the login PATH for Git, gh or glab, configured ACP commands and their runtimes. Use only trusted absolute PATH entries. Managers do not source shell profiles. Check the unlocked login Keychain, session D-Bus and unlocked Secret Service collection, or Windows Credential Manager respectively.
3. Inspect existing jobs, files (including links and overrides) and `batonic daemon status`. A failed query alone cannot prove absence. One polling lock and IPC address cover the whole account across state paths. Never delete locks or stop an unidentified process. Resolve conflicts first. Follow registration and polling above, enable at least one trusted checkout with `batonic project enable "<absolute path>"`, test `batonic daemon` in the foreground and stop it before installation.
4. Review a private copy. Replace all sample paths literally, including PATH. Keep the executable separate from the `daemon` and `--supervised` arguments. Reject control characters, relative paths and PATH separators inside entries. No shell, tilde or variable substitution. On Unix create the destination directory if missing. Stage the edited file at a fresh path in the destination directory with mode 0600. Set `stage` to that absolute path. The examples link it into place without replacement. Check for an existing destination including dangling links and directories first. Stop on any unexpected result. After successful linking unlink only the staging name.

## macOS
[LaunchAgent](services/io.batonic.daemon.plist) · Escape XML text once (`&amp;`, `&lt;`, `&gt;`). Spaces need no quotes inside strings. Stage without a .plist suffix to avoid discovery. Use the logged-in GUI domain. Inspect with `launchctl print "$job"` before installation. Bootstrap starts the job.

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

After graceful exit restart with `launchctl kickstart "$job"`. To remove after exit, run `launchctl bootout "$job"`, confirm unload and unlink only the reviewed plist.

## Linux
[systemd user unit](services/batonic.service) · Use the default user config directory below or the actual XDG config home. Check `systemctl --user cat batonic.service` and lingering (`loginctl show-user "$(id -un)" -p Linger`). Avoid lingering for login-only operation. Use double quotes as shown, double literal percent signs in both directives and reject dollar signs, backslashes and double quotes in sample paths. Stage as `batonic-preview.service`.

```sh
file="${XDG_CONFIG_HOME:-${HOME:?}/.config}/systemd/user/batonic.service"
systemd-analyze --user verify "$stage" &&
  test -f "$stage" && test ! -L "$stage" && test ! -e "$file" && test ! -L "$file" &&
  ln "$stage" "$file" && unlink "$stage" &&
  systemctl --user daemon-reload && systemctl --user enable --now batonic.service
systemctl --user status batonic.service
journalctl --user -u batonic.service -n 30
```

After graceful exit restart with `systemctl --user start batonic.service`. For removal after exit run `systemctl --user disable batonic.service`, unlink the verified unit and run `systemctl --user daemon-reload`.

## Windows
[PowerShell task](services/register-task.ps1) · Use a non-elevated interactive PowerShell session in the reviewed script directory. Place batonic.exe under `Tools & Agents` in LocalAppData. The script passes the raw path separately from arguments, rejects percent expansion and uses the same SID for logon and execution. Check Task Scheduler for existing tasks and stale actions before opting in. Run lines separately and stop on error.

```powershell
$name = 'Batonic-' + [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
.\register-task.ps1
.\register-task.ps1 -Install
Start-ScheduledTask -TaskPath '\' -TaskName $name
Get-ScheduledTask -TaskPath '\' -TaskName $name
Get-ScheduledTaskInfo -TaskPath '\' -TaskName $name
```

After graceful exit repeat Start-ScheduledTask. For removal after exit verify the action and SID, then run `Unregister-ScheduledTask -TaskPath '\' -TaskName $name`. If policy blocks registration, keep foreground operation.

## Manual verification and rollback

- Opt in separately on each OS. Compare manager PID or action, account, binary, state and `batonic daemon projects` with expectations. Check `batonic daemon status`, `batonic daemon tasks` and private `logs/` under the state directory. Live IPC alone cannot prove which job owns it. Verify one worker per enabled project and successful access to disposable credentials. In the test profile try a locked store, expect safe failure without fallback, unlock and retry. For `daemon.poll_failed` check the project ID, checkout, login PATH, credential session and network. Never share raw logs or environment dumps.
- Sleep and wake, then log out and back in. Check resumed polling, single ownership, no duplicate work or orphan agents and keychain availability. Record OS, versions and redacted results. Before restart, upgrade or removal, quiesce work, verify ownership, run `batonic daemon stop` and wait for manager exit, child cleanup and loss of live status. Stop acknowledgement is asynchronous. Investigate any disagreement before continuing.
- For upgrade save the stopped state privately, including SQLite sidecars, definition and old binary. Remove startup as above, install the verified replacement at the same path and repeat setup and checks. On failure remove the new registration, preserve failed state and restore the old binary and definition with compatible state. Never blindly downgrade a migrated database or replay stale work. For uninstall leave state, worktrees and credentials intact and verify no launch on next login.

## Offline evidence

The existing [native matrix](../.github/workflows/ci.yml) runs `go test ./...` and smoke-tests the built CLI. With live test switches unset, reproduce the focused checks from the repository root.

```sh
go test ./internal/cli ./internal/ipc ./internal/agent ./internal/credential ./internal/daemon -count=1 -run '^(TestServiceLifecycle|TestDaemonCommands|TestLifecycle|TestCancelWaitsForDescendant|TestStoreErrors|TestProcessRecovery)$'
```

[Lifecycle](../internal/cli/service_test.go) copies the CLI test executable into a spaced path and runs the dispatcher twice with isolated state, a missing checkout, private IPC and a simulated lock. [Commands](../internal/cli/daemon_test.go) cover contention and redaction. Separate tests cover [native IPC](../internal/ipc/ipc_test.go), [descendant cleanup](../internal/agent/server_test.go), [mock credential failure](../internal/credential/key_test.go) and [restart recovery](../internal/daemon/process_recovery_test.go). Production account locking and manager behavior require manual verification.
