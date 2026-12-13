# Platforms and limitations

ada runs on Linux (x64, arm64), macOS (arm64) and Windows (x64, arm64). The Linux binaries are fully static and run on any distribution.

On Linux and macOS, the `bash` tool uses `ADA_SHELL` if set, otherwise `bash` from `PATH` (or `/bin/bash`), falling back to `sh` (from `PATH` or `/bin/sh`) when `bash` isn't installed.

On Linux and macOS, keychain items use `service=ada` and the credential name as `account`. Saved keys and sign-ins from earlier Ada builds still work.

## Windows

- Keys are stored in Credential Manager as `ada:<name>`. Saved keys and sign-ins from earlier Ada builds still work.
- The `bash` tool uses Git for Windows' bash if installed (or `ADA_SHELL`), otherwise PowerShell.
- **There is no sandbox.** `sandbox: "require"` refuses to run shell commands or MCP servers, and the `explore` agent has no shell.
- Config and data live in `%USERPROFILE%\.config\ada` and `%USERPROFILE%\.local\share\ada`.
- Ctrl+Z does not suspend.

## Limitations

- **Network** is all or nothing; there is no per-host allowlist.
- **Rewind** only tracks `write` and `edit`, not files changed by shell commands, and only restores files inside the write roots.
- **Images** are sent as-is, up to 5 MB and 8000×8000 pixels. Pass a path with `--image` or attach an image via ACP.
- **MCP:** sampling and elicitation requests are declined.
- **Sub-agents** can be started by plugins and the `agent` tool.
- **ACP v2** is still a preview spec and may change.
- **macOS:** the Seatbelt sandbox doesn't run in CI yet.
- **Subscriptions:** ChatGPT and Grok only (see [Providers](providers.md)). `ada usage` doesn't report Grok plans yet, and the Codex browser sign-in needs port 1455 free.
- **Not supported:** Bedrock, Vertex, Azure OpenAI, and Claude Pro/Max or Copilot subscriptions.

## Compatibility

Ada project directories, environment variables, plugin APIs and ACP extensions use the Ada namespace. Oi v0.1.22 sessions can move between the two tools as [checkpoints](rewind.md#checkpoints).

The [development test commands](development.md#testing) cover providers, shell tools, file rewind, CLI input and ACP clients.
