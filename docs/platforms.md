# Platforms and limitations

| Platform | Supported processors | Shell | Sandbox |
| --- | --- | --- | --- |
| macOS | Apple silicon | Bash or sh | Seatbelt |
| Linux | x64, arm64 | Bash or sh | Landlock where available |
| Windows | x64, arm64 | Git Bash or PowerShell | Unavailable |

See [installation options](getting-started.md#install). The standalone download includes everything Ada needs to start. Set `ADA_SHELL` to choose a different shell. Run `ada doctor sandbox` to check whether your machine can isolate commands.

## Windows

- Configuration lives in `%USERPROFILE%\.config\ada` and data in `%USERPROFILE%\.local\share\ada`.
- Credentials appear in Credential Manager as `ada:<name>`.
- With `"sandbox": "require"`, Ada refuses shell commands and local MCP processes. The `explore` sub-agent has no shell.
- Ctrl+Z does not suspend Ada.

## Limitations

- [Rewind](rewind.md) restores tracked files inside writable folders. It cannot undo shell commands.
- Images must fit within 5 MB and 8000 × 8000 pixels. Attach them with `--image FILE` or an ACP editor.
- [MCP](mcp.md) servers cannot request model sampling or user input through elicitation.
- [ACP](integrations.md#acp) v2 is a preview. Use v1 if your editor requires it.
- [Subscription sign-in](providers.md#subscriptions) supports ChatGPT and Grok. For ChatGPT browser login, keep port 1455 free or use `ada login codex --device`.
- Bedrock, Vertex and Azure OpenAI require a compatible gateway. Claude Pro, Claude Max and Copilot subscriptions are unsupported.
