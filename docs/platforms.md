# Platforms and limitations

| Platform | Supported processors | Shell | Sandbox |
| --- | --- | --- | --- |
| macOS | Apple silicon | Bash or sh | Seatbelt |
| Linux | x64, arm64 | Bash or sh | Landlock where available |
| Windows | x64, arm64 | Git Bash or PowerShell | Unavailable |

[Install Ada](getting-started.md#install) and run `ada doctor sandbox` to check local isolation. Set `ADA_SHELL` to choose another shell.

## Windows

- By default, Ada stores configuration in `%USERPROFILE%\.config\ada` and data in `%USERPROFILE%\.local\share\ada`. Set `XDG_CONFIG_HOME` or `XDG_DATA_HOME` to change the respective parent folder.
- Credentials appear in Credential Manager as `ada:<name>`.
- With `"sandbox": "require"`, Ada refuses shell commands and local MCP processes. The `explore` sub-agent has no shell.
- Ctrl+Z does not suspend Ada.

## Limitations

- [Rewind](rewind.md) restores tracked files inside writable folders. It cannot undo shell commands.
- Images must fit within 5 MiB and 8000 × 8000 pixels. [Paste a local image path](getting-started.md#terminal-shortcuts) in the terminal, use `--image FILE` or attach the image in an ACP editor.
- [MCP](mcp.md) supports forms and browser requests with an interactive client. Model sampling is unavailable.
- [ACP](integrations.md#acp) v2 is a preview. Use v1 if your editor requires it.
- For [ChatGPT sign-in](providers.md#subscriptions), keep port 1455 free or use `ada login codex --device`.
- Bedrock, Vertex and Azure OpenAI require a compatible gateway. Claude Pro, Claude Max and Copilot subscriptions are unsupported.
