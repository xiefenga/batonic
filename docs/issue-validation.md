# GitHub issue-to-PR acceptance

[Foreground polling](polling.md) · [Roadmap](roadmap.md) · [简体中文](zh/issue-validation.md)

On 2026-12-27 we ran the foreground CLI on macOS arm64 with a registered private sandbox, two existing App installations and an isolated Batonic home. We selected two new issues individually to leave older experiments untouched. Both had the sole owner as assignee and verified assignment and label events.

The real Pi ACP adapter used a local model fixture that supplied a fixed shell tool call. The tool read the issue, created a development branch, wrote a two-line file, checked both lines and their count, ran `git diff --cached --check`, committed, pushed and opened a PR. The fixture exercises the execution path. It does not evaluate independent model reasoning or a paid service.

| Target | Polls | Tasks / runs / turns | GitHub evidence |
|---|---:|---|---|
| Default | 10 | 1 / 1 / 1 | Issue #6, PR #7, native closing relationship |
| Non-default | 10 | 1 / 1 / 1 | Issue #8, PR #9, explicit body reference and matching base branch, no native closing relationship |

Each PR had one commit and a passing sandbox check. Repository activity showed one branch creation per issue by the registered Coder bot. The PR author, repository, branches and exact head matched. Both PRs remain open. The original checkout stayed on its original branch.

The first check for PR #7 returned an ambiguous result. A later read with the same App identity confirmed a unique match. The cause of the initial discrepancy is unknown. We added a read-only recheck during this experiment. The second poll recorded the verified PR without restarting the Coder. The final implementation also pins the observed branch and SHA on a blocked run. Further polls did not start new work. PR #9 was confirmed on the first pass.

## Repeat offline

The [acceptance tests](../internal/daemon/acceptance_test.go) use real SQLite connections and Git worktrees with simulated GitHub and ACP peers. They verify persistence before prompting, repeated input, a continuation, late evidence, changed heads, revocation, controls and ambiguous outcomes.

```sh
go test -count=1 -race -run '^TestOffline' ./internal/daemon
```

Review, repairs and background polling are outside this check. [#23](https://github.com/xiefenga/batonic/issues/23) still covers organization approval and enforcement on protected targets.
