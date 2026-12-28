# Getting started

Use Ada from a terminal or an [ACP editor](integrations.md#acp). If Ada is already installed, [connect a model](#first-run).

## Install

### Standalone binary

On macOS (Apple silicon) or Linux, install Ada with curl.

```sh
curl -fsSL https://ada.agi.li/install.sh | sh
```

On Windows, use PowerShell.

```powershell
irm https://ada.agi.li/install.ps1 | iex
```

The installer downloads the latest [GitHub release](https://github.com/miantiao-me/ada/releases/latest), verifies its checksum and installs Ada in `~/.local/bin` on macOS and Linux or `%LOCALAPPDATA%\Programs\ada` on Windows. Run `ada --version` to verify the installation.

Set `ADA_VERSION` to pin a release, `ADA_INSTALL_DIR` to install elsewhere, or `ADA_RELEASES_URL` to use a mirror for installation and updates. Relative install paths are resolved from the directory where you run the installer.

Standalone releases check for updates in the background once a day. Run `ada update` to update now, or set `"auto_update": false` to turn off automatic updates.

### npm

With Node.js 22 or later, run Ada once with `npx ada` or install it globally.

```sh
npm install -g ada
```

Keep optional dependencies enabled so npm can install the native binary for your platform. Update with `npm install -g ada@latest`.

The agent starts at v2. The 1.x package is a separate build tool. To pin a version in CI, use an exact version such as `npx --yes ada@2.0.0 --version`.

### Homebrew

On Apple silicon or Linux (x64 or arm64), use the Ada repository as a Homebrew tap.

```sh
brew tap miantiao-me/ada https://github.com/miantiao-me/ada &&
brew install miantiao-me/ada/ada
```

Run `brew upgrade ada` to update or `brew uninstall ada` to remove the binary.

### mise

Install the latest stable release globally on [supported platforms](platforms.md).

```sh
mise use -g github:miantiao-me/ada@latest
```

Run `mise upgrade github:miantiao-me/ada` to update. To pin Ada for a project, add an exact release to the project's `mise.toml` and run `mise install`.

```toml
[tools]
"github:miantiao-me/ada" = "2.0.0"
```

For a prerelease, use a version such as `{ version = "2.0.0-beta.1", prerelease = true }` in place of `"2.0.0"`. Homebrew and mise manage their own upgrades. Running `ada update` prints the corresponding command and leaves the installed binary intact.

## First run

Open a terminal in the folder you want Ada to work in. Choose one way to connect a model.

### ChatGPT or Grok

Run `ada login codex` for ChatGPT or `ada login grok` for Grok. Follow the sign-in link. On a remote machine, add `--device` to sign in from a different device.

Sign-in lists the models available to your account. Start `ada`, enter `/model provider/model` with an ID from that list, then type your question. Ada saves your selection. For a single run, use `-m` instead.

```sh
ada models codex
ada -m codex/gpt-6.2-sol -p "Explain recursion in one sentence"
```

Replace the example ID with one listed for your account. For Grok, use `ada models grok`. Check [subscription usage](providers.md#subscriptions) with `ada usage codex` or `ada usage grok`.

### Magpie

Start [Magpie](providers.md#magpie), run `ada login magpie` and press Enter twice to use the local gateway. Run `ada models magpie` and copy a full model ID into `/model`. Check usage and balances with `ada usage magpie`.

### API key or local model

By default Ada uses `deepseek/deepseek-flash`. Set `DEEPSEEK_API_KEY` in your environment, then run the following command.

```sh
ada --profile tiny -p "Explain recursion in one sentence"
```

For other models, including Ollama and LM Studio, see [Providers](providers.md). Use `ada models` to find model IDs and `ada doctor models` to check your settings.

## Work with files

Start `ada` for a conversation. Type `/mode ask` to review proposed edits and commands. Attach a file with `@notes.md` or [select a range of lines](prompts.md#mentions). Press Ctrl+C to cancel a turn and enter `/exit` to quit.

```sh
ada --profile research -p "Summarize notes.md and list the open questions"
ada --profile coding -p "Fix the failing test and rerun it"
ada -c                   # continue the latest session here
ada --no-save            # keep this conversation in memory
```

In the default `auto` mode, Ada can edit ordinary files in the workspace without asking. When prompted, review the request and any diff. Enter `y` to approve once, `a` to save the proposed rules when offered, or press Enter to deny. [Permission rules](permissions.md) apply to all profiles.

Use [profiles and task limits](tasks.md) to control what Ada can do. Use [Rewind](rewind.md) to undo changes made with `write` or `edit`. Commands run in a shell can change files outside this history.

## Diagnostics and sessions

```sh
ada doctor models sandbox --json
ada doctor mcp plugins sessions --deep
ada sessions --live --json
ada log --json
```

Start with `ada doctor` for local checks. Narrow the report to `runtime`, `sessions`, `sandbox`, `models`, `skills`, `plugins` or `mcp`. Use `--deep` only in a trusted project. It can run plugins, contact servers and check your session database.

Run `ada sessions --live` to find active tasks and pending approvals. Use `ada sessions` to find a saved session ID, then `ada log SESSION_ID` to inspect it or `ada -s SESSION_ID` to continue. If a task was interrupted, check the last tool's effects before [recovering it](tasks.md#recovery).

Use `--json` with `doctor`, `sessions`, `log`, `models` and `mcp list`. For `doctor`, exit code 0 includes warnings. Failed checks return 1, invalid options return 2 and cancellation returns 130.

## Scripting

```sh
ada -p "Summarize notes.md"
ada --read-only --no-save --prompt-file - --output-format json < prompt.txt
```

The first command writes the answer to stdout and progress to stderr. The second reads a prompt from stdin and prints a JSON result. Use `stream-json` for one update per line. Structured output and runs without an interactive terminal deny calls that require confirmation. See [Integrations](integrations.md) for CI and editor setups.

## Next

- [Configure defaults](configuration.md) or [choose a different model](providers.md).
- [Add project instructions](prompts.md#project-instructions) and [connect MCP servers](mcp.md).
- [Recover an interrupted task](tasks.md#recovery) or [export a conversation](rewind.md#export-a-transcript).
