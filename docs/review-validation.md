# GitHub review and repair validation

[Foreground polling](polling.md) · [Roadmap](roadmap.md) · [简体中文](zh/review-validation.md)

## Controlled sandbox run

On 2026-12-27, Batonic ran the real Pi ACP adapter on macOS arm64 with a local model fixture supplying fixed shell commands. We scoped foreground polls to a new issue in the private sandbox. The two registered Apps kept their original permissions. No workflow or branch protection changed.

| Step | Evidence on sandbox PR #11 |
|---|---|
| Implementation | The Coder opened one PR for issue #10 with a two-line fixture. A later read confirmed the initially ambiguous link without another write. |
| Review | The independent Reviewer submitted a formal change request against the first commit, with an inline finding on line two. |
| Combined repair | A test-only Go build overlay replaced a passing CI observation with a failed result for just that repository and initial SHA. The dispatcher saw both failures together, restored the exact Coder session, and recorded one repair round. |
| Response | Repository activity attributed the new push to the Coder. The Coder changed line two, tested the file and replied to the original comment. |
| Re-review | The regular build restored the original Reviewer session in a detached worktree at the new SHA. A formal approval by the same numeric Reviewer ID and successful native checks led to `AwaitingMerge`. |

SQLite recorded four runs with one turn each, one distinct session per role and one repair. The initial change request and new approval applied to different commits. The Reviewer had no code write permission. The sandbox PR remains open.

The native sandbox workflow only reports actor identity. It passed on both revisions. The simulation exercised combined dispatch and session continuity. It did not exercise diagnosis of a real failed job or an autonomous model. No production command or setting injects CI results.

## Offline checks

```sh
go test -race -count=1 ./internal/workflow ./internal/platform/github ./internal/store ./internal/daemon
```

The [combined repair tests](../internal/daemon/review_acceptance_test.go) use real SQLite connections and worktrees with simulated peers. They cover both reviewer session policies, delayed CI, stale evidence, an open thread after approval and the repair limit. [Merge tests](../internal/daemon/terminal_test.go) cover closed and open issues, closure without merge and an unverifiable merging actor. [Cleanup tests](../internal/daemon/cleanup_test.go) exercise dirty, unmanaged and mismatched trees and retained local branches.

## Outstanding gate

[#58](https://github.com/xiefenga/batonic/issues/58) tracks a native code failure combined with review feedback, re-approval, a human merge, issue verification and post-merge cleanup in a suitable sandbox. Internal trials remain pending. [#23](https://github.com/xiefenga/batonic/issues/23) separately tracks organization approval and branch restrictions.
