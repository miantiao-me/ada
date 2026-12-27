<img src="assets/icon.svg" width="64" height="64" alt="ada">

Ada is a headless coding agent. Launch it from an ADE over ACP, run a task from your shell, or stream JSON events to a CI job. One Go binary handles sessions, tools and permissions. It includes MoeJS for JavaScript plugins and Codemode.

## Install

Install [Ada](https://ada.agi.li) with Node.js 22 or later, or run it directly with `npx ada`. The coding agent starts at v2. For prereleases, use `npx ada@next`.

```sh
npm install -g ada
```

With Homebrew on Apple silicon or Linux, add this repository as a tap and install the stable release. Before the first stable release, use `brew install --HEAD miantiao-me/ada/ada` for the second command.

```sh
brew tap miantiao-me/ada https://github.com/miantiao-me/ada &&
brew install miantiao-me/ada/ada
```

With mise, install the latest stable binary on macOS, Linux or Windows.

```sh
mise use -g github:miantiao-me/ada@latest
```

To install a standalone binary on macOS or Linux, run

```sh
curl -fsSL https://ada.agi.li/install.sh | sh
```

On Windows, use PowerShell.

```powershell
irm https://ada.agi.li/install.ps1 | iex
```

Run `ada update` to see the upgrade command for your package manager. Standalone installers verify release checksums. Standalone builds check for updates daily or when you run `ada update`.

## Quick start

```sh
ada                              # chat one line at a time
ada login codex                  # sign in with a ChatGPT subscription
ada login grok                   # sign in with a Grok subscription
ada -p "fix the failing test"    # one-shot; answer on stdout
ada -c                           # continue the latest session in this directory
ada -m openai/gpt-6.2-sol        # any provider/model
ada --prompt-file - --output-format json < prompt.txt
ada acp                          # editor integration over stdin and stdout
```

The default model is `deepseek/deepseek-flash`. Set `DEEPSEEK_API_KEY` or choose another model with `--model`.

After signing in, pass a listed `codex/` or `grok/` model to `-m provider/model` or type `/model provider/model` during a conversation.

## Features

- **Any model.** Anthropic, OpenAI, Gemini, DeepSeek, OpenRouter, Ollama, LM Studio, and every provider on [models.dev](https://models.dev). Switch mid-session.
- **Subscriptions.** Sign in with a ChatGPT or Grok plan (`ada login codex`, `ada login grok`) instead of an API key.
- **Optional sandbox.** With `--sandbox on`, commands run under Landlock (Linux) or Seatbelt (macOS): writes stay in the workspace unless a command names another directory, which is approved like any write there.
- **Approvals.** File changes show their diff first; permission rules allow, ask or deny ahead of time.
- **Rewind.** Move back to any point in a session and the files follow. The next prompt starts a new branch.
- **Sub-agents.** Delegate tasks to agents that run in parallel, in the background, or in their own git worktree.
- **Extensible.** MCP servers, skills, custom commands, hooks and JavaScript plugins.
- **Automation.** Read a prompt from stdin, stream JSON events or connect an editor over ACP v1 or v2.

## Documentation

- [Getting started](docs/getting-started.md) · Installation, CLI and scripting
- [Configuration](docs/configuration.md) · [Providers](docs/providers.md) · [Permissions](docs/permissions.md)
- [Prompts, commands and skills](docs/prompts.md) · [Tools](docs/tools.md) · [Rewind](docs/rewind.md)
- [Sub-agents](docs/subagents.md) · [Codemode](docs/codemode.md) · [MCP](docs/mcp.md) · [Hooks](docs/hooks.md) · [Plugins](docs/plugins.md)
- [Integrations](docs/integrations.md) · JSON output and ACP
- [Security model](docs/security.md) · [Architecture](docs/architecture.md) · [Platforms and limitations](docs/platforms.md)
- [Development](docs/development.md): building, testing, releases · [Design](DESIGN.md)

## Build

```sh
make build              # Go 1.26, build/ada
```

## License

[MIT](LICENSE)

---

Inspired by [oi](https://github.com/egoist/oi).
