# Register a trusted GitHub project

[Home](../README.md) · [Settings](architecture.md#configuration-and-filesystem) · [简体中文](zh/registration.md)

Registration checks your checkout, verifies two GitHub Apps and saves a local binding. It does not start polling, run an agent or merge anything. Register only repositories you trust. Future automation can execute project instructions on your computer.

## Before you start

- Install Git, `gh` and the configured ACP commands on your PATH. Both roles default to `codex-acp`. The CLI checks that executables exist without starting them.
- Use a working tree with exactly one GitHub.com remote. HTTPS and Git SSH addresses are accepted for detection. Fetch and push must identify the same repository. Remove embedded credentials and check the effective Git author name and email.
- Unlock your [system credential store](decisions.md). Use your personal GitHub login as owner, including for organization repositories. The owner must own both Apps.

## Register and resume

```sh
batonic project register ./checkout --owner alex
```

1. Open the one-time local link on the same machine. Keep the proposed Coder name. If the name is taken, retry with `--app-suffix` and up to eight letters or digits. The loopback form expires after ten minutes. Treat its link as private.
2. Save the printed App ID. Install the App using **Only select repositories** and choose the intended repository. When prompted, rerun with the saved ID. Repeat for Reviewer. Without the saved ID an incomplete registration can start a new App setup.
3. To reuse keys already stored by Batonic, supply both IDs. Replace the sample numbers with your own.

```sh
batonic project register ./checkout --owner alex --coder-app 123 --reviewer-app 456
```

Private Apps are the default. For a repository outside the owner's account, reuse authorized Apps or explicitly request public Apps with `--public-apps`. Public Apps can be installed by other accounts. An organization administrator may need to approve installation. Wait for approval and rerun with both IDs. Keep Reviewer code access read-only.

## After registration

The command prints the local project ID on stdout. Setup instructions and warnings go to stderr. Check target branch rules and bypass permissions separately when Batonic cannot verify them. A successful registration does not prove that only humans may merge.

The default home is `~/.batonic`. Override it with an absolute `BATONIC_HOME`. SQLite stores paths, identity metadata and credential references in `batonic.db`. App keys stay in the system credential store. Keep agent commands in `config.yaml` under the global home. A project can select a registered agent in `projects/<project-id>/config.yaml`. Batonic ignores repository-local settings.

Repeat the command for the same path to verify the existing registration. A changed owner, remote, author or App binding requires investigation. Registration preserves the original binding on conflict.
