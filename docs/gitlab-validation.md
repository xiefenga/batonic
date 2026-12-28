# GitLab sandbox validation

The [no-CI run](https://github.com/xiefenga/batonic/issues/94) used a private personal project on GitLab CE 19.7. Auto DevOps was off, CI was disabled and GitLab created zero pipelines. No runner was provisioned. The [offline foreground test](polling.md) uses local fixtures and synthetic tokens. Its pipeline and combined repair coverage is separate from this run.

## Registration and permissions

The trusted origin was an HTTPS reverse proxy. GitLab advertised a different HTTP clone origin. Registration succeeded after explicit consent to the mismatch. No credentials went to the advertised URLs.

Two distinct Developer project bots used separate tokens. The Coder had `api` and `write_repository`, the Reviewer had `api` and `read_repository`. Rotation revoked both old tokens and preserved both numeric bot IDs and the registration.

Protected `main` prohibited direct pushes and force pushes and required at least Maintainer to merge. Both tokens still had broad `api` access. The role threshold alone cannot establish human-only merge enforcement.

## Observed workflow

1. Batonic skipped an issue without the trigger label and accepted the owner assignment and trigger once both were present.
2. The Coder pushed the initial commit and opened a draft MR. The independent Reviewer raised one blocking inline finding. The same Coder session pushed a repair and replied in the original thread. The Reviewer resolved it.
3. Both push events and the MR author matched the Coder's numeric ID. GitLab linked the human author and bot committer on both commits. Default `git blame` credited the human.
4. GitLab showed the first SHA-guarded approval, but the proxy reported HTTP 409. Batonic blocked the task because the outcome was uncertain. After [#92](https://github.com/xiefenga/batonic/issues/92), an explicit fresh review withdrew the bot approval, confirmed its absence and obtained a new approval bound to the repaired head SHA. The next poll verified the approval receipt.
5. The owner merged in the browser without squashing. Batonic did not merge. The issue closed and both managed worktrees were removed.

## Remaining validation

Keep live tests opt-in. [#72](https://github.com/xiefenga/batonic/issues/72) remains open for the following checks.

- **Live CI** — Exercise branch and MR pipelines and a repair combining CI and review failures.
- **Merged results** — Verify that a live merged results pipeline corresponds to the current source commit.
- **Edition and deployment** — Verify supported change requests, approval rules and human-only merge restrictions on deployments that offer them.
- **GitHub regression** — The self-hosted development PRs for #71 and #92 exercised repairs, independent review, seven passing checks, delegated browser merge and cleanup. A new [dedicated GitHub sandbox](github-validation.md) run is still pending.
