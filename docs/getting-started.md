# Getting started

[Install Ada](#install), then [connect a model](#first-run). You can work in any folder without a Git repository or a config file.

## Install

Choose one method for your [platform](platforms.md). Verify with `ada --version`. Run `ada update` to update a standalone binary or see your package manager's update command.

### Homebrew

macOS (Apple silicon) and Linux

```sh
brew install ada
```

Update with `brew upgrade ada` or remove with `brew uninstall ada`.

### Standalone binary

macOS (Apple silicon) and Linux

```sh
curl -fsSL https://ada.agi.li/install.sh | sh
```

Windows PowerShell

```powershell
irm https://ada.agi.li/install.ps1 | iex
```

The installers verify SHA-256 checksums for the [release](https://github.com/miantiao-me/ada/releases/latest) archive and executable. macOS and Linux need `gzip`.

- If `ada` is missing from `PATH`, add `~/.local/bin` or, on Windows, `%LOCALAPPDATA%\Programs\ada`.
- Set `ADA_INSTALL_DIR` for a different folder, `ADA_VERSION` to pin a release or `ADA_RELEASES_URL` for a mirror.
- To disable daily updates, set `"auto_update": false` in [configuration](configuration.md).

### npm

With Node.js 22+ and optional dependencies enabled, try `npx ada` or install globally.

```sh
npm install -g ada
```

Update with `npm install -g ada@latest`. In CI, pin v2 or later with a command like `npx --yes ada@2.0.0 --version`. Version 1.x is a separate build tool.

### mise

```sh
mise use -g github:miantiao-me/ada@latest
```

Update with `mise upgrade github:miantiao-me/ada`. To pin a project version, add this to `mise.toml` and run `mise install`.

```toml
[tools]
"github:miantiao-me/ada" = "2.0.0"
```

For a prerelease, replace `"2.0.0"` with `{ version = "2.0.0-beta.1", prerelease = true }`.

## First run

Ada can [edit workspace files by default](permissions.md#auto-mode). Start in `ask` mode from your project folder to review edits and commands first.

```sh
ada --mode ask
```

Press **Ctrl+G** to choose a model. If you see **Not ready**, connect a provider below. After sign-in, choose a default if prompted. Ada keeps a working default.

### ChatGPT or Grok

Enter `/login codex` for ChatGPT or `/login grok` for Grok. Follow the sign-in link. Over SSH, run `ada login codex --device` or `ada login grok --device` in your shell. See [plans and usage](providers.md#subscriptions).

### Magpie

Start [Magpie](providers.md#magpie), enter `/login magpie` and press Enter twice for the local defaults.

### API key or local model

Export `DEEPSEEK_API_KEY` before launch for the default `deepseek/deepseek-flash`. For another [API key](providers.md#api-keys) or a [local server](providers.md#local-models), select the model with `ada -m provider/model`.

## Work with files

Try `Read @README.md and tell me how to run this project`. Replace `@README.md` with a file in your folder or [select specific lines](prompts.md#mentions).

- Enter `/status` to check the folder, model and permissions. Use `/mode ask` to review changes or start `ada --read-only` to block edits.
- Run `ada -c` in the same folder to continue. `ada --no-save` keeps history in memory. File changes persist.
- [Rewind](rewind.md) can undo `write` and `edit` changes. Back up files before running shell commands.

## Terminal shortcuts

While Ada works, type `Use the 2025 figures` and press **Enter** to [guide the current task](tasks.md#guide-a-running-task). `[next model call]` previews your correction while the current reply continues.

Press **Ctrl+Enter** to queue a separate turn, or **Ctrl+J** if your terminal treats Ctrl+Enter as Enter. `[1 queued]` shows how many turns are waiting. Images always queue during a task. At an idle prompt, all three shortcuts send immediately.

| Shortcut | Action |
| --- | --- |
| Ctrl+C | Cancel the current turn. When idle, clear the draft or exit if empty. |
| Ctrl+P | Find a command or skill. Type `/model` or `/resume` followed by a space to filter models or sessions. |
| Ctrl+G | Switch models without losing your draft or attachments. |
| Ctrl+N | Resume a recent session in this folder. |
| Ctrl+R | Recall a message, including an unsent prompt after a connection error. |
| Ctrl+O | Review the last reply. Scroll with arrows or Page Up/Down, search with `/`, jump with `n` or `N` and close with `q`. |
| Ctrl+D | Exit at an empty prompt. You can also enter `/exit`. |

- **Drafts** support multiline paste in terminals with bracketed paste. Move with ↑ and ↓. Shift+Enter inserts a line break where supported.
- **Images** attach when you paste a local PNG, JPEG, GIF or WebP path on its own. Quotes and escaped spaces work. Backspace after `[Image]` removes it.
- **Lists** filter as you type. Use arrows to move, Enter to fill the prompt and Enter again to submit. Esc or Ctrl+C keeps the draft. Switching sessions or rewinding resets recall and reply review.

## Diagnostics and sessions

| Goal | Command |
| --- | --- |
| Check the model, endpoint and credentials | `ada doctor models` |
| Check local setup | `ada doctor` or `ada doctor sandbox --json` |
| Find active sessions | `ada sessions --live` |
| List pending questions and timers | `ada waits` |
| Find saved sessions | `ada sessions` here or `ada sessions --all` across folders |
| Inspect or resume by ID | `ada log SESSION_ID` or `ada -s SESSION_ID` |

Filter `ada doctor` by `runtime`, `sessions`, `sandbox`, `models`, `skills`, `plugins` or `mcp`. Use `--deep` only in trusted projects. It can run plugins, contact servers and check the database. Exit codes are 0 for success including warnings, 1 for failed checks, 2 for invalid options and 130 for cancellation.

## Scripting

`ada --read-only "Summarize notes.md"` writes one answer to stdout and progress to stderr. See [pipes and JSON](integrations.md#cli).

## Next

- [Set defaults](configuration.md), [choose a profile](tasks.md#profiles-and-workspaces) or [add project instructions](prompts.md#project-instructions).
- [Connect an editor](integrations.md#acp), [use an SDK](integrations.md#sdks) or [add MCP tools](mcp.md).
- [Recover interrupted work](tasks.md#recovery) or [export a conversation](rewind.md#export-a-transcript).
