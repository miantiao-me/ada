# Getting started

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/miantiao-me/ada/main/website/public/install.sh | sh
```

On Windows:

```powershell
irm https://raw.githubusercontent.com/miantiao-me/ada/main/website/public/install.ps1 | iex
```

This installs a checksum-verified binary to `~/.local/bin` (Windows: `%LOCALAPPDATA%\Programs\ada`). Set `ADA_VERSION` to pin a release, `ADA_INSTALL_DIR` to install elsewhere, or `ADA_RELEASES_URL` to use a mirror for installation and updates. Relative install paths are resolved from the directory where you run the installer.

Published releases check for updates in the background once a day. Run `ada update` to update now, or set `"auto_update": false` to turn off automatic updates. You can also [build Ada from a local checkout](development.md#build).

## First run

Set `DEEPSEEK_API_KEY` to use the default model, `deepseek/deepseek-flash`. To store a key in your OS keychain, pass it on stdin to `ada secret set <provider>`. See [Providers](providers.md) for other environment variables.

For a subscription, run `ada login codex` or `ada login grok`. Pass one of the listed models to `ada -m provider/model`.

## Usage

```sh
ada                              # one prompt per line
ada -c                           # continue the latest session in this directory
ada --no-save                    # ephemeral session (keep the conversation in memory)
ada -p "fix the failing test"    # one-shot: answer on stdout, activity on stderr
ada --prompt-file prompt.txt     # one-shot: read the prompt from a file (or - for stdin)
ada doctor                       # check sandbox, model and credentials
```

During a conversation, use `/help` to list commands, `/model provider/model` to switch models and `/mode ask` to review tool calls. Attach files with `@path`. Ctrl+C cancels a turn. Type `/exit` to quit.

When a tool needs permission, review the request and any proposed changes. Enter `y` to allow once, `a` to save the displayed rules when offered, or press Enter to deny. A pipe supplies prompts only. Structured output and runs without a terminal deny requests that require an interactive decision.

`AGENTS.md` in the workspace (and in `~/.config/ada/`) is added to the system prompt.

## Scripting

`ada -p` (or `ada --prompt-file <path>`, with `-` to read from stdin) takes `--output-format text|json|stream-json`. `json` prints one result object when the turn ends. `stream-json` prints one object per line for each update, then the result. `--image FILE` sends images with the prompt, `--no-save` runs without saving session or prompt history to disk, `-y` turns on auto mode, and `--yolo` approves every call without review.

## Next

- [Configuration](configuration.md) and [Permissions](permissions.md)
- [Prompts, commands and skills](prompts.md)
- [Rewind](rewind.md): `ada log`, `ada rewind`, checkpoints
- [MCP](mcp.md) and [Integrations](integrations.md): `ada acp`
