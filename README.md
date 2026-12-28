<img src="assets/icon.svg" width="64" height="64" alt="ada">

Ada is a headless agent for your terminal, editor and scripts. Ask it to compare documents, investigate a failing test or edit files. Choose a [profile](docs/tasks.md#profiles-and-workspaces) to control which tools it can use.

## Install

On macOS (Apple silicon) or Linux, install [Ada](https://ada.agi.li) with curl.

```sh
curl -fsSL https://ada.agi.li/install.sh | sh
```

On Windows, use PowerShell.

```powershell
irm https://ada.agi.li/install.ps1 | iex
```

Both installers verify the download checksum. Run `ada --version` to check the installation.

### Package managers

With Node.js 22 or later, run Ada once with `npx ada` or install it globally.

```sh
npm install -g ada
```

On Apple silicon or Linux, add this repository as a Homebrew tap and install the stable release.

```sh
brew tap miantiao-me/ada https://github.com/miantiao-me/ada &&
brew install miantiao-me/ada/ada
```

With mise, install the latest stable binary on macOS, Linux or Windows.

```sh
mise use -g github:miantiao-me/ada@latest
```

Run `ada update` to see the upgrade command for your package manager. Standalone builds check for updates daily or when you run `ada update`.

## Run your first task

Choose how to connect a model.

| Account | What to do |
| --- | --- |
| DeepSeek | Set `DEEPSEEK_API_KEY` in your environment. Ada uses `deepseek/deepseek-flash` by default. |
| ChatGPT | Run `ada login codex` and pick a model from the list. |
| Grok | Run `ada login grok` and pick a model from the list. |
| [Magpie](docs/providers.md#magpie) | Start Magpie, run `ada login magpie` and press Enter twice for local defaults. |
| Another provider or a local model | Follow the [provider guide](docs/providers.md) and run `ada models`. |

For the default model, try a question that needs no files.

```sh
ada --profile tiny -p "Explain recursion in one sentence"
```

Signing in leaves the default model unchanged. For a signed-in account, add `-m provider/model` to the command. Copy the full ID from `ada models`. To save your choice, run `ada` and enter `/model provider/model`.

Run `ada doctor models` if you cannot connect. Check limits and balances with `ada usage codex`, `ada usage grok` or `ada usage magpie`.

## Choose a profile

| To do this | Run |
| --- | --- |
| Chat using the text you supply | `ada --profile tiny` |
| Compare documents without editing them | `ada --profile research -p "Compare the proposals in notes/ and cite the files"` |
| Change code and run tests | `ada --profile coding -p "Fix the failing test and rerun it"` |

In a conversation, type `/mode ask` to review proposed changes before they run, `/help` for commands and `/exit` to quit. Run `ada -c` in the same directory to continue. You can [rewind](docs/rewind.md) edits made by the file tools. Shell changes require a separate backup or version control.

## Guides

- [Get started](docs/getting-started.md) with installation, model selection and saved sessions.
- [Choose a provider](docs/providers.md), [set defaults](docs/configuration.md) and [manage permissions](docs/permissions.md).
- [Set task limits](docs/tasks.md), [delegate to sub-agents](docs/subagents.md) and [reuse prompts or skills](docs/prompts.md).
- [Choose tools](docs/tools.md), [connect MCP servers](docs/mcp.md) and [combine calls with Codemode](docs/codemode.md).
- [Review and trust a project](docs/security.md#trust-a-project), [load plugins](docs/plugins.md) and [run hooks](docs/hooks.md).
- [Answer a paused task](docs/tasks.md#questions-and-waits), [copy a conversation](docs/rewind.md#copy-a-conversation) or [connect over HTTP](docs/integrations.md#connect-over-http).
- [Connect an editor over ACP or automate tasks in CI](docs/integrations.md).
- Check [security settings](docs/security.md) and [platform limits](docs/platforms.md).

## License

[MIT](LICENSE)

## Inspiration

Ada draws inspiration from [oi](https://oi.egoist.dev/), [fx](https://fx.sh/) and [pi](https://pi.dev/).
