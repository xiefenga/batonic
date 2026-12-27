# GitHub registration and attribution

[Roadmap](roadmap.md) · [Registration](registration.md) · [简体中文](zh/github-validation.md)

## Evidence from Batonic

On 2026-12-27, the CLI registered a private personal sandbox with two existing installations on macOS arm64. The developer had stored an App key per role in the system keychain. Repeating registration returned the same project ID. SQLite contained one project and two role bindings. The developer checkout was untouched. Registration alone did not start polling.

The [opt-in test](../internal/platform/github/sandbox_test.go) used Batonic's Go GitHub adapter, managed process environment and worktree code to repeat the [earlier standalone PR #4 experiment](decisions.md#private-sandbox-experiment). The Coder opened sandbox PR #5 and repaired the second line of a two-line file. A second, read-only observation verified the results again.

| Check | Result |
|---|---|
| Repository and actors | Both installations were limited to the selected repository for each grant. The two numeric bot IDs differed. |
| Git history | Both commits in `git log --format=fuller` showed the owner as author and the Coder bot as committer. Default `git blame` attributed each line to the owner under a different commit. |
| Platform evidence | GitHub linked both accounts and their expected email addresses. Repository activity independently identified the Coder as the branch creator and subsequent pusher. The same bot opened the PR. The sandbox identity check passed. |
| Reviewer | The Reviewer could read the repository. A push dry run against the disposable branch returned HTTP 403. |
| Signatures and restrictions | Both commits were unsigned. The default branch reported `protected: false`. The branch rules API returned HTTP 403. The CLI warned that direct push protections and human-only merging could not be verified. |

This was a controlled integration test. It did not run an autonomous issue workflow. Organization approval, rejection of bot writes and merges on a protected target, and signed commit enforcement remain unverified. No protection rules were changed. Keep [#23](https://github.com/xiefenga/batonic/issues/23) open for the remaining sandbox checks.

## Reproduce safely

Use a dedicated personal repository named `batonic-…-sandbox` and two registered GitHub Apps. Supply these environment variables from the verified registration. Never put tokens or private keys in them.

- `BATONIC_SANDBOX_REPO` and `BATONIC_SANDBOX_REPOSITORY_ID` identify the repository by full name and numeric ID.
- `BATONIC_SANDBOX_OWNER_ID`, `BATONIC_SANDBOX_OWNER_NAME` and `BATONIC_SANDBOX_OWNER_EMAIL` identify the owner and Git author. Use the owner's GitHub noreply email.
- `BATONIC_SANDBOX_CODER_APP_ID` and `BATONIC_SANDBOX_REVIEWER_APP_ID` select the system credential entries.

With `BATONIC_SANDBOX_MODE=create` and no branch variable, the test creates a random branch, pushes two commits and leaves an open PR. Capture the printed branch name. If interrupted, inspect the remote before any new write. Set `BATONIC_SANDBOX_MODE=observe` and `BATONIC_SANDBOX_BRANCH` to recheck the recorded branch without writing.

```sh
go test -count=1 -timeout 5m -v -run '^TestSandboxAttribution$' ./internal/platform/github
```

To test both token sources across actual expiry, set `BATONIC_SANDBOX_MODE=expiry` and run the following command. It takes about an hour and writes no repository data.

```sh
go test -count=1 -timeout 70m -v -run '^TestSandboxExpiry$' ./internal/platform/github
```
