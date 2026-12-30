# Getting started

[Install Ada](#install), [connect a model](#first-run) and run a task in your project folder. You can also use an [ACP editor](integrations.md#acp).

## Install

Pick one method for your [platform](platforms.md). Run `ada --version` to verify it and `ada update` to update a standalone binary or see the package manager command.

### Homebrew

macOS (Apple silicon) and Linux

```sh
brew install ada
```

Use `brew upgrade ada` to update or `brew uninstall ada` to remove it.

### Standalone binary

macOS (Apple silicon) and Linux

```sh
curl -fsSL https://ada.agi.li/install.sh | sh
```

Windows PowerShell

```powershell
irm https://ada.agi.li/install.ps1 | iex
```

The installers download a gzip archive from the latest [GitHub release](https://github.com/miantiao-me/ada/releases/latest) and verify the SHA256 checksums of both the archive and the executable. Linux and macOS require `gzip`. The default directory is `~/.local/bin` or `%LOCALAPPDATA%\Programs\ada` on Windows.

- Set `ADA_INSTALL_DIR` for a different path, `ADA_VERSION` to pin a release or `ADA_RELEASES_URL` for a mirror.
- To disable daily updates, set `"auto_update": false` in [configuration](configuration.md).

### npm

Use Node.js 22+ with optional dependencies enabled. Run once with `npx ada` or install globally.

```sh
npm install -g ada
```

Update with `npm install -g ada@latest`. Pin v2 or later in CI, for example `npx --yes ada@2.0.0 --version`. Version 1.x is a separate build tool.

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

Choose a connection below. No configuration file is required. If the default model has no credentials, press Ctrl+G in the terminal to choose from connected providers or use `/login codex` or `/login grok`. Ada offers to save a default after sign-in. A working default stays in place. Run `ada models` to see model IDs. Use `-m provider/model` for one task or `/model provider/model --global` in a conversation to save a default.

### ChatGPT or Grok

Run `ada login codex` or `ada login grok` and follow the sign-in link. Over SSH, append `--device`. See [subscriptions](providers.md#subscriptions) for plans and usage.

### Magpie

Start [Magpie](providers.md#magpie), run `ada login magpie` and press Enter twice for local defaults. Choose an ID from `ada models magpie`.

### API key or local model

Set `DEEPSEEK_API_KEY` to use the default `deepseek/deepseek-flash`. For Ollama, LM Studio or another provider, see [Providers](providers.md).

```sh
ada "Explain this project"
```

## Work with files

Open your project and run `ada`. The default `auto` mode can edit ordinary workspace files immediately. Enter `/mode ask` to [review changes](permissions.md) first. Attach a file with `@notes.md` or [select lines](prompts.md#mentions). Ctrl+C cancels a turn and `/exit` quits.

```sh
ada --read-only "Review the latest changes"
ada "Fix the failing tests"
ada -c "Run them again"
ada --no-save   # keep this session in memory
```

[Profiles and limits](tasks.md) control which tools run. [Rewind](rewind.md) can undo `write` and `edit` changes. Back up files before running shell commands.

## Terminal shortcuts

Paste multiple lines into [one draft](integrations.md#cli). Use **↑** and **↓** to move between lines and **Shift+Enter** to insert a line break in supported terminals. Paste a local image path to attach it as `[Image]`. Press **Backspace** just after the label to remove it.

While Ada works, press **Enter** to add instructions to the next model call in the current task. Press **Ctrl+Enter** to [queue a separate turn](integrations.md#cli). Use **Ctrl+J** if your terminal cannot distinguish Ctrl+Enter. Messages with images queue as separate turns while Ada works. At an idle prompt, all three keys send your message immediately.

At an idle prompt, **Ctrl+C** clears the current draft. With an empty prompt it exits. While Ada works, **Ctrl+C** cancels the current turn. Use `/exit` or press **Ctrl+D** at an empty prompt to quit.

In a list, type to filter and use the arrow keys to move. Enter fills the prompt. Review it and press Enter again to submit. Esc or Ctrl+C closes the list and keeps your draft. If you choose a model while writing, your draft returns after the command runs, with the cursor and attachments in place.

| Shortcut | Action |
| --- | --- |
| Ctrl+P | Find a command, including skills. Type `/model` or `/resume` followed by a space to filter models or sessions. |
| Ctrl+G | Choose a model. Connected providers appear first. If none are connected, choose a sign-in command. |
| Ctrl+N | Resume a recent session in this folder. |
| Ctrl+R | Recall recent messages in this conversation, including an unsent prompt after a connection error. |
| Ctrl+O | Review the latest reply. Use the arrows or Page Up and Page Down to scroll, `/` to search, `n` and `N` to jump between matches, and `q` to close. |

These shortcuts work while the terminal is waiting for a new message. History and reply review stay in memory and clear when you switch conversations or rewind. Login, approvals and questions use separate prompts.

## Diagnostics and sessions

| Goal | Command |
| --- | --- |
| Check your connection | `ada doctor models` |
| Check local setup | `ada doctor` or `ada doctor sandbox --json` |
| Find pending approvals | `ada sessions --live` |
| Inspect or resume a session | `ada sessions` for this folder or `ada sessions --all` across folders, then `ada log SESSION_ID` or `ada -s SESSION_ID` |

Filter `doctor` by `runtime`, `sessions`, `sandbox`, `models`, `skills`, `plugins` or `mcp`. Use `--deep` only in trusted projects. It can run plugins, contact servers and check the session database. Exit codes are 0 for success including warnings, 1 for failed checks, 2 for invalid options and 130 for cancellation.

## Scripting

Use `ada "Summarize notes.md"` for one answer on stdout. Progress goes to stderr. See [Integrations](integrations.md) for JSON output, CI and SDKs.

## Next

- [Set defaults](configuration.md), [add instructions](prompts.md#project-instructions) or [connect MCP](mcp.md).
- [Recover an interrupted task](tasks.md#recovery) or [export a conversation](rewind.md#export-a-transcript).
