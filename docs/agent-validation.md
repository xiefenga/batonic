# ACP adapter validation

[Roadmap](roadmap.md) · [Execution lifecycle](architecture.md#acp-execution-lifecycle) · [简体中文](zh/agent-validation.md)

## What ran

On 2026-12-27 the opt-in [adapter test](../internal/agent/adapter_test.go) ran Batonic's Go ACP client on macOS arm64. It started installed adapter processes in temporary working directories with isolated homes. Codex, Claude Code and Pi used synthetic credentials and a local HTTP model fixture. Antigravity used an empty home and a loopback endpoint without credentials. No paid model or platform account participated.

| Adapter | Session evidence | Tools and settings |
|---|---|---|
| Codex ACP 2.18.0, Codex CLI 0.180.0 | Resume and load advertised. Resume tested. | Inherited `agent`. The fixture used `exec_command` to overwrite a file and to run a separate terminal command. An additional permission request in `read-only` was cancelled. |
| Claude Agent ACP 0.120.1, Agent SDK 0.3.355 | Resume and load advertised. Resume tested. | Inherited `auto`. `Write` and `Bash` created the expected files. An additional write request in `default` was cancelled. |
| Pi ACP 0.0.36, Pi 1.11.0 | Only load advertised for restoration. Load with replay tested. | Inherited `off`. `write` and `bash` created the expected files. A test extension used `ctx.ui.confirm`. Batonic cancelled the resulting permission request. |
| Antigravity CLI 1.6.4 | Resume and load advertised. | With `--cloud_code_endpoint` set to the local fixture, `session/new` returned `-32000` (authentication required) before any HTTP request reached it. Restoration, prompts, permissions, tools and interruption remain unverified. |

The first three adapters each received two prompts in A, then an unrelated prompt in B in another process. A third process restored A by ID. The HTTP fixture confirmed that the next request contained A's original prompt, follow-up and answer without B's marker. Unknown IDs and conflicting option requirements blocked execution. The conflict check supplied a different mode for Codex and Claude Code and an unsupported value for Pi. Mode names have agent-specific meanings.

The fixture also interrupted a turn when the model request arrived and checked process cleanup. File tests read the resulting files directly. Tool calls came from fixed test responses. Real-model behavior, long sessions after compaction and adapter runs on Linux and Windows remain unverified. The earlier [standalone probes](decisions.md#experiments-and-limitations) are separate evidence.

## Reproduce

Install the versions above outside the checkout. Put the adapter commands, Node.js, `codex` and `pi` on `PATH`. Run in a trusted environment. Temporary homes isolate settings but do not sandbox executable code.

```sh
go test -count=1 -tags acpintegration -v -run TestAdapters ./internal/agent
```

Missing executables produce skipped subtests. Check the individual results. Ordinary tests use helper processes and require no adapters.
