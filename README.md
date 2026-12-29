<img src="assets/icon.svg" width="64" height="64" alt="Ada">

[Ada](https://ada.agi.li) is a headless agent for your terminal, editor and CI. Ask it to trace a bug, compare documents or run tests. You choose the model, tools and permissions.

## Install

### Package managers

[Homebrew](docs/getting-started.md#homebrew) for macOS (Apple silicon) and Linux

```sh
brew install ada
```

Use `npx ada` with Node.js 22+ or install via [npm](docs/getting-started.md#npm) or [mise](docs/getting-started.md#mise). Check your installation with `ada --version`.

### Standalone binary

macOS (Apple silicon) and Linux

```sh
curl -fsSL https://ada.agi.li/install.sh | sh
```

Windows PowerShell

```powershell
irm https://ada.agi.li/install.ps1 | iex
```

## Run your first task

Set `DEEPSEEK_API_KEY` for the default model, or sign in with `ada login codex` (ChatGPT), `ada login grok` or [`ada login magpie`](docs/providers.md#magpie). If the default model has no credentials, choose a model when prompted. You can also run `ada models` and use `-m provider/model` for one task.

```sh
ada "Explain this project"
ada --read-only "Review the latest changes"
ada "Fix the failing tests"
ada -c "Run them again"
```

See [Getting started](docs/getting-started.md) for setup or run `ada doctor models` to troubleshoot.

## Choose a profile

```sh
ada --profile research -p "Summarize the setup steps in README.md"
ada --profile coding -p "Fix the failing test and rerun it"
```

[Profiles](docs/tasks.md#profiles-and-workspaces) control tool access. `tiny` starts without tools, `research` is read-only and `coding` can edit files and run commands. Ordinary workspace edits run automatically by default. To review them first, start `ada` and enter `/mode ask`.

## Guides

- [Models](docs/providers.md) · [Configuration](docs/configuration.md) · [Permissions](docs/permissions.md) · [Project trust](docs/security.md#trust-a-project)
- [Task limits](docs/tasks.md) · [Pending questions](docs/tasks.md#questions-and-waits) · [Rewind edits](docs/rewind.md) · [Copy a conversation](docs/rewind.md#copy-a-conversation)
- [Tools](docs/tools.md) · [Codemode](docs/codemode.md) · [Sub-agents](docs/subagents.md) · [Prompts and skills](docs/prompts.md)
- [MCP](docs/mcp.md) · [Plugins](docs/plugins.md) · [Hooks](docs/hooks.md) · [Security](docs/security.md) · [Platforms](docs/platforms.md)
- [CLI, CI and ACP](docs/integrations.md) · [Node.js, Python and Go SDKs](docs/integrations.md#sdks) · [HTTP](docs/integrations.md#connect-over-http)

## License

[MIT](LICENSE)

## Inspiration

[oi](https://oi.egoist.dev/) · [fx](https://fx.sh/) · [pi](https://pi.dev/)
