# Run one GitHub implementation pass

[Registration](registration.md) · [Roadmap](roadmap.md) · [简体中文](zh/polling.md)

Use only a trusted, registered checkout. This command can run local tools with your agent's permissions, push a branch and open a PR. A worktree provides no operating system sandbox. Check target protections and human-only merge restrictions separately. Back up an existing database before upgrading. The task migration preserves registrations but older builds cannot open schema version 2.

```sh
batonic project poll ./checkout --issue 42
```

Omit `--issue 42` to scan all open issues once. Registration alone never enables polling. The foreground process handles eligible issues sequentially, prints task states and skip reasons, then exits. A blocked implementation returns a nonzero status. Background scheduling, automatic review and crash recovery are planned.

## Eligibility and destination

The sole assignee must be the registered owner. The default trigger is `batonic::implement`. All configured labels must be present. The current assignment and every required label need timeline evidence from actors with verified write, maintain or admin access. Unverifiable triggers are skipped. Batonic rechecks eligibility and the target revision before prompting.

The target defaults to the repository's default branch. To select an existing alternative, add one standalone line to the issue body.

```text
Target branch: release/1.5
```

Use a simple branch name with ASCII letters, digits, underscores, dots, slashes or hyphens. Duplicate or invalid directives block work. The Coder chooses a separate development branch. Default targets require GitHub's native closing relationship. Other targets require a matching issue reference in the PR body. Both paths check the repository, numeric Coder identity, branches and exact head commit.

## Prompts and results

The [embedded template](../internal/prompt/templates/coding.md) can be replaced by `prompts/coding.md` under the global Batonic home. The Go template receives `.Repository`, `.Issue`, `.Target` and `.Continuation`. Both renderings must be nonempty. Agent options and explicit environment values belong in the global configuration. Keep secrets out of templates. The managed Git and gh helpers use scoped App credentials.

A session is saved before the first prompt. Continuation is limited by `execution.max_turns` and requires a clean, unchanged detached baseline with no matching PR. Uncertain writes stop the writer. A subsequent poll can confirm a late PR for the recorded branch and SHA without starting another writer. Preserve blocked worktrees for inspection. `Reviewing` means the PR is verified and awaits review. Batonic never merges it.
