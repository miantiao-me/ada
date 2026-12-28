# Getting started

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

The default installation uses a checksum-verified stable release. To build the latest source, use `brew install --HEAD miantiao-me/ada/ada` after adding the tap. Homebrew installs Go for this build.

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

### Build from source

On macOS or Linux, build the latest source with Go 1.26, Git and Make.

```sh
git clone --depth 1 https://github.com/miantiao-me/ada &&
cd ada && make build && ./build/ada --version
```

Run `./build/ada` from the checkout. For Windows, see the [build instructions](development.md#build).

## First run

Set `DEEPSEEK_API_KEY` to use the default model, `deepseek/deepseek-flash`. To store a key in your OS keychain, pass it on stdin to `ada secret set <provider>`. See [Providers](providers.md) for other environment variables.

For a subscription, run `ada login codex` or `ada login grok`. Pass one of the listed models to `ada -m provider/model`.

## Usage

```sh
ada                              # one prompt per line
ada -c                           # continue the latest session in this directory
ada --no-save                    # ephemeral session (keep the conversation in memory)
ada -p "Summarize notes.md"    # one-shot: answer on stdout, activity on stderr
ada --prompt-file prompt.txt     # one-shot: read the prompt from a file (or - for stdin)
ada doctor                       # check sandbox, model and credentials
```

During a conversation, use `/help` to list commands, `/model provider/model` to switch models and `/mode ask` to review tool calls. Attach files with `@path`. Ctrl+C cancels a turn. Type `/exit` to quit.

When a tool needs permission, review the request and any proposed changes. Enter `y` to allow once, `a` to save the displayed rules when offered, or press Enter to deny. A pipe supplies prompts only. Structured output and runs without a terminal deny requests that require an interactive decision.

Ada includes the workspace and user (`~/.config/ada/`) `AGENTS.md` files in the system prompt. File tools pick up additional instructions from directories along the path to a file or a search root. If a change would be the first time the model sees those instructions, Ada pauses the change so the model can review them and submit it again. Directory instructions can use up to 32 KiB per file and 128 KiB in the current context. If a limit prevents Ada from loading the full rules, file edits pause until the rules fit. A shell command uses the workspace instructions. Ada does not parse paths out of shell scripts.

See [Tasks](tasks.md) for profiles, model routing, task limits and recovery.

## Diagnostics and sessions

```sh
ada doctor models sandbox --json
ada doctor mcp plugins sessions --deep
ada sessions --live --json
ada log <session-id> --json
```

Choose any combination of `runtime`, `sessions`, `sandbox`, `models`, `skills`, `plugins` and `mcp`. The default checks use local configuration. In a trusted workspace, `--deep` can load plugins, contact configured MCP servers, resolve model names online and run SQLite's integrity check. JSON diagnostics include a status and message for each check. Warnings allow exit code 0. Failed checks return 1, invalid options return 2 and cancellation returns 130.

`sessions --live` lists local processes using the same database, including sub-agents and sessions waiting for permission. Ephemeral sessions stay private. After a process interruption, check the effects of the last tool call before continuing with `ada -c` or `ada -s <id>`. Ada waits for your next prompt.

Use `--json` or `--output-format json` with `doctor`, `sessions`, `log`, `models` and `mcp list`.

## Scripting

`ada -p` (or `ada --prompt-file <path>`, with `-` to read from stdin) takes `--output-format text|json|stream-json`. `json` prints one result object when the turn ends. `stream-json` prints one object per line for each update, then the result. `--image FILE` sends images with the prompt, `--no-save` runs without saving session or prompt history to disk, `-y` turns on auto mode, and `--yolo` approves every call without review.

## Next

- [Configuration](configuration.md) and [Permissions](permissions.md)
- [Prompts, commands and skills](prompts.md)
- [Rewind](rewind.md): `ada log`, `ada rewind`, checkpoints
- [MCP](mcp.md) and [Integrations](integrations.md): `ada acp`
