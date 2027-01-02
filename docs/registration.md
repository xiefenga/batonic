# Register a trusted project

[Home](../README.md) · [Settings](architecture.md#configuration-and-filesystem) · [简体中文](zh/registration.md)

Registration checks your checkout, verifies the selected identity and saves a local binding. It does not start polling, run an agent or merge anything. Register only repositories you trust. Future automation can execute project instructions on your computer.

New GitHub and GitLab registrations are disabled for [daemon polling](polling.md#foreground-daemon). Re-registration and token rotation preserve your choice. Stop the daemon before rotating credentials so active runs can finish using the current bindings.

## Choose a project identity

Choose one command in a trusted checkout with a configured Git author name and email. Detection accepts GitHub.com HTTPS or SSH addresses and GitLab.com HTTPS. Supply a trusted `--host` for self-managed GitLab. Managed pushes never use SSH keys.

```sh
batonic project register .
batonic project register . --identity personal
batonic project register . --identity single-bot --owner alex
batonic project register . --identity dual-bot --owner alex
batonic project register . --host https://gitlab.example.com --identity personal
```

- `personal` is the new-project default. Sign in on the matching host with `gh auth login` or `glab auth login`. GitHub requires push permission. GitLab requires at least Developer access and a login allowing API and Git writes. Personal credentials may allow writes to other repositories, merges or protection bypass. Check the account and branch rules before polling. If the CLI cannot return the host token, restore that login. Batonic ignores ambient token overrides and never tries another account.
- `single-bot` registers only the Coder. Create one GitHub App as below or reuse it with `--coder-app`. For GitLab pipe one Coder project token on stdin. The owner can review the bot's changes where platform policy allows.
- `dual-bot` uses the two identities below. Upgrades, restarts and repeat registration preserve the saved mode. Explicit App flags without a mode and the legacy `register-gitlab` command default to dual-bot on new projects. Never mix personal and bot credentials. Restore the original binding if account, repository or author changes.

The human owner always authors the commits. The registered Coder commits, pushes, opens the PR/MR and repairs it. The first two modes use independent local review. A local pass in status or history gives no platform approval. Merge on the platform. The two-bot and optional Merger instructions below apply to dual-bot.

## Separate sandbox checks (new modes unverified live)

1. In a dedicated GitHub sandbox exercise each mode. Check initial and repair commits with `git log --format=fuller`, default `git blame`, linked accounts, actual push actors in activity and PR authorship. Verify an unrelated PR by the same person is never claimed.
2. Repeat in a dedicated GitLab project with project events, MR authorship, target protections, proxy and CA checks. On both hosts change logins, fail CI, restart and advance the head. Verify one repair per round, no native writes from local review and native verdicts for dual-bot. Historical sandbox results do not validate the new modes.

## Before you start

- Install Git, `gh` and the configured ACP commands on your PATH. Both roles default to `codex-acp`. Before polling, [check Coder full access and sign in the Reviewer](polling.md#codex-acp). The CLI checks that executables exist without starting them.
- Use a working tree with exactly one GitHub.com remote. HTTPS and Git SSH addresses are accepted for detection. Fetch and push must identify the same repository. Remove embedded credentials and check the effective Git author name and email.
- Unlock your [system credential store](decisions.md). Use your personal GitHub login as owner, including for organization repositories. The owner must own both Apps.

## Register and resume

```sh
batonic project register ./checkout --identity dual-bot --owner alex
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

## Register a GitLab project

Install Git, `glab` and your ACP adapters. Registration and token rotation do not launch agents. Run a [foreground pass](polling.md) explicitly after checking protections. The [GitLab sandbox run](gitlab-validation.md) verified registration and token rotation behind an HTTPS reverse proxy.

1. Configure the human author's Git name and email in a trusted checkout. Use one credential-free remote (HTTPS by default) with matching fetch and push URLs. Nested groups are supported. Supply the trusted origin explicitly, without a trailing slash.
2. Create two [project access tokens](https://docs.gitlab.com/user/project/settings/project_access_tokens/) with the Developer role. For username `alex`, name them `alex Batonic Coder` with `api` and `write_repository`, and `alex Batonic Reviewer` with `api` and `read_repository`. Omit `write_repository` from Reviewer.
3. Unlock the system credential store. Pipe the two tokens from a secret manager to the following command, one per line, Coder first. Keep tokens out of command arguments, configuration files and remote URLs.

```sh
batonic project register-gitlab ./checkout --host https://gitlab.example.com --owner alex
```

Registration checks both tokens against GitLab REST. Review warnings and confirm neither bot can push to or merge into the target branch. Check push rules and approval policies separately. The broad `api` scope can permit code writes even without `write_repository`.

After rotating a token in GitLab, rerun the command with both current tokens. Batonic requires the same project, owner, bot identities and Git author. It stages separate system credentials and switches both references together in SQLite. Creating a replacement bot with the same name changes its numeric ID and fails verification.

### Register through an HTTPS reverse proxy

By default, GitLab’s advertised clone URL must match the trusted origin and full project path. If GitLab behind a proxy advertises an internal address such as `http://gitlab:8080/team/sub/demo.git`, use this option on first registration. Pipe the two token lines as above.

```sh
batonic project register-gitlab ./proxy --owner alex --host https://git.example.org --allow-advertised-origin-mismatch
```

Only the scheme, host or port of the advertised URL may differ. Batonic never contacts that internal address or follows redirects. `--allow-advertised-origin-mismatch` changes only the clone URL metadata check. An HTTP `--host` independently requires `--allow-http`. Both Git fetch and push must use the origin selected by `--host` and the same full path, including all subgroups. Omit credentials, queries, fragments and encoded path separators from URLs.

Batonic saves the policy per project across restarts, token rotation and role startup. You can omit the flag during rotation. Existing registrations remain strict and rotation cannot relax the policy. Project configuration cannot enable it.

### Internal hosts and HTTP consent

Use a lowercase DNS name (including a single label), dotted decimal IPv4 address or bracketed IPv6 address. An optional port from 1 to 65535 must have no leading zeros, as in `https://gitlab:8443`. Fetch and push must match the exact scheme, host, explicit port and full project path.

If the registered HTTPS origin ends in a DNS root dot, as in `https://gitlab.example.`, keep that dot in both Git URLs and in `--host` during token rotation.

**HTTP exposes tokens and code in cleartext and cannot authenticate the server.** Use the command below only if you accept that risk for this project. Pipe the tokens as above. Batonic warns before transmitting either token. Private addresses, repository settings, advertised clone URLs and redirects cannot authorize HTTP.

```sh
batonic project register-gitlab ./lab --owner alex --host http://192.0.2.10:8080 --allow-http
```

Consent survives restarts and applies only to the registered project and origin. Repeat `--allow-http` when rotating HTTP credentials. Rotation cannot change the origin. HTTPS rejects this flag. The proxy option controls advertised URL checks independently.

At role startup, Git matches credentials by origin and path. Each role’s glab uses a private loopback endpoint that sends the project token only to the registered origin. REST, Git and glab reject redirects. Local fixtures with synthetic tokens cover redirect rejection. The sandbox run verified that credentials stayed off the advertised HTTP origin.

### IPv6 and project certificate trust

Use lowercase, compressed IPv6 such as `[2001:db8::1]`. Batonic rejects alternate spellings, zone identifiers and IPv4-mapped addresses. Keep the same brackets and port in Git URLs and `--host`.

HTTPS uses system trust by default. To select an enterprise CA or explicitly trust a self-signed server certificate for this project, pipe the tokens as above and run the following command.

```sh
batonic project register-gitlab ./corp --owner alex --host 'https://[2001:db8::1]:8443' --ca-file /etc/company/gitlab.pem
```

Use an absolute path outside the checkout to a regular PEM file of at most 1 MiB. Include only valid certificates. Private keys, symbolic links and hard links are rejected. On Unix, group and other users must have no write access. HTTP rejects `--ca-file`. Remove repository TLS overrides and remote-specific proxies.

Batonic saves a copy of the certificates with the project for its REST, Git and glab traffic only. Restart and token rotation do not reread the original file. Omit `--ca-file` during rotation or supply identical contents. Rotation cannot change trust. Certificates must be current and the server certificate must match the DNS name or IP address. If verification fails, check the chain, name and validity dates and keep TLS verification enabled.

During foreground polling, Git uses a private remote helper and the role’s loopback proxy. The helper requires the exact registered origin and repository, with an optional `.git` suffix and optional trailing slash. A nested repository or a change from an omitted port to `:443` fails this check. For HTTPS the proxy verifies Git smart HTTP requests with the configured project or system trust roots. Remove repository `insteadOf` and `pushInsteadOf` rules before registration.

## Optional Merger registration

Manual merge remains the default. This command registers a credential for the daemon. It does not enable merging, start polling or add a merge trigger. Use the registered checkout root. Supply the secret on standard input from a trusted secret manager or protected file outside the checkout. Do not put the secret in arguments, environment variables or project settings.

For GitHub, create a separate App owned by the registered owner. Select only the intended repository. Grant metadata and pull requests read access and contents write access. Replace the example App ID with its numeric ID.

```sh
batonic project register-merger ./checkout --app-id 12345 < "$HOME/.private/merger.pem"
```

For GitLab, use HTTPS and a separate Developer project access token with only the `api` scope. Name the project bot `{username} Batonic Merger`.

```sh
batonic project register-merger ./checkout < "$HOME/.private/merger.token"
```

The local registration command verifies the identity before storing the credential in the system keyring. SQLite holds IDs and a credential generation. Rotate by repeating the command with the same identity. Reconcile pending or queued requests before changing actors. Deny direct pushes and bypass privileges on the target. The Coder and Reviewer must remain unable to merge. If the host cannot verify the target rules, queue or method, merge manually on the platform.
