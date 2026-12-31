<img src="assets/icon.svg" width="64" height="64" alt="Ada">

[Ada](https://ada.agi.li) is a headless agent for your terminal, editor and CI. Ask it to explain a codebase, compare documents or fix a failing test. You choose the model and which changes to approve.

## Install

### Package managers

On Apple silicon Macs and Linux, use [Homebrew](docs/getting-started.md#homebrew).

```sh
brew install ada
```

With Node.js 22+, try `npx ada` or [install with npm](docs/getting-started.md#npm). You can also [pin a version with mise](docs/getting-started.md#mise).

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

Check the installation with `ada --version`. **Ada can edit workspace files by default.** In your project folder, run `ada --mode ask` to review edits and commands first.

Press **Ctrl+G** to choose a model or sign in. You can also set `DEEPSEEK_API_KEY` before launch or [use a local model](docs/providers.md#local-models).

For a read-only conversation, try these commands in your shell.

```sh
ada --read-only "How do I run the tests in this project?"
ada -c "Which tests cover sign-in?"
```

`-c` continues the latest conversation in this folder. To work on a fix, start a new task with `ada --mode ask "Fix the failing sign-in test and rerun it"`.

## Choose a profile

[Profiles](docs/tasks.md#profiles-and-workspaces) select tools for a task. `research` can read and search without a shell. `coding` can edit files and run commands. `tiny` starts without tools.

```sh
ada --profile research "Compare the setup instructions in README.md and docs/"
```

## Guides

- [Get started](docs/getting-started.md) · [Choose a model](docs/providers.md) · [Set defaults](docs/configuration.md) · [Check platform support](docs/platforms.md)
- [Control permissions](docs/permissions.md) · [Review project trust](docs/security.md#trust-a-project) · [Undo edits](docs/rewind.md) · [Recover a task](docs/tasks.md#recovery)
- [Add instructions and skills](docs/prompts.md) · [Delegate tasks](docs/subagents.md) · [Browse tools](docs/tools.md) · [Combine calls](docs/codemode.md)
- [Connect MCP](docs/mcp.md) · [Add plugins](docs/plugins.md) · [Set up notifications](docs/hooks.md)
- [Use the CLI in CI](docs/integrations.md#ci) · [Connect an editor](docs/integrations.md#acp) · [Use an SDK](docs/integrations.md#sdks) · [Connect over HTTP](docs/integrations.md#connect-over-http)

## License

[MIT](LICENSE)

## Inspiration

[oi](https://oi.egoist.dev/) · [fx](https://fx.sh/) · [pi](https://pi.dev/)
