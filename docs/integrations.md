# Integrations

[Connect a model](getting-started.md#first-run) before using the [CLI](#cli), [CI](#ci), an [ACP editor](#acp) or an [SDK](#sdks).

## CLI

```sh
ada --read-only "Summarize notes.md" --json
ada --output-format stream-json < prompt.txt
```

Use `ada help` or `ada help models` to see available commands and flags. A positional prompt such as `ada "Summarize notes.md"` runs one task. Use `ada -p "help"` or `ada -- help` to send literal text that looks like a command. After `--`, every argument is part of the prompt.

In a terminal, `ada` opens a conversation. In terminals with bracketed paste, a multiline paste stays in one editable draft until you send it. The line count and `↵` marks show where the lines break. Use ↑ and ↓ to move between lines. Shift+Enter inserts a line break if your terminal reports it separately from Enter.

Paste a local PNG, JPEG, GIF or WebP path on its own to attach the image. Ada recognizes quoted paths and escaped spaces. You can type a message before or after `[Image]`. Backspace just after the label removes the attachment. When you send a draft with images during a task, Ada queues it as one separate turn.

At an idle prompt, Enter, Ctrl+Enter and Ctrl+J all send your message. While Ada works, choose when your text takes effect.

| Key | What happens while Ada works |
| --- | --- |
| Enter | Add instructions to the current task’s [next model call](tasks.md#guide-a-running-task). If the task has stopped accepting input, Ada queues a new turn. |
| Ctrl+Enter or Ctrl+J | Queue a separate user turn. Ada starts queued turns automatically in order after the current task finishes. |

The draft holds up to 1 MiB. To send more than 64 KiB of text while Ada works, press Ctrl+Enter or Ctrl+J to queue it as a separate turn. For prompts larger than 1 MiB, use `ada --prompt-file path`.

Use Ctrl+J if your terminal sends the same key for Enter and Ctrl+Enter. You can queue a new task and still use Enter to guide the current one. During `/compact`, Ada saves new messages for the next turn. Approvals and questions use a separate prompt and leave your draft and queue intact.

Run local commands such as `/exit` on a line of their own. If a message starts with a slash, add a few words before it to send it as text. Code starting with `//` or `/*` goes directly to the model.

Slash commands and messages queued behind them stay in order. If a session, model or permission change fails, Ada pauses the queue and returns each follow-up to the editor for review. Press Enter to send the draft or Ctrl+C to discard it. At an empty prompt, Ctrl+C exits. During a task or a command such as `/usage`, Ctrl+C cancels it.

Wait for the sign-in prompt before entering an API token. Ada discards text typed ahead of a terminal sign-in, including when the login command fails. This keeps credentials out of the conversation.

When input is piped or redirected, Ada reads it as a single task. A positional prompt goes before that input. Use `ada -i` for one prompt or slash command per line. With piped input, a failed CLI command stops the script before the next line runs. `-p` takes its prompt from the argument and leaves stdin available for `--steer-stdin`.

Read stdout for results and stderr for diagnostics. Redirected diagnostics are plain text. If Ada cannot write a reply to a file, it reports `WriteFailed` and exits with status 1. You can still review the last reply with Ctrl+O when stdout is redirected and stderr is a terminal.

`--json` is shorthand for `--output-format json` and returns one object per task. `stream-json` emits one update per line followed by the result. Use `--no-save` for an in-memory session. See [task limits](tasks.md#limits-and-structured-results) for deadlines, budgets and schemas.

### Terminal status and resume

Rex and other terminals that support [OSC 7501](https://www.superlogical.com/rex/docs/build/program-status) can show when Ada is working, needs approval, an answer or a sign-in, or has finished. Ada sends these updates to stderr in text mode when stderr is a terminal. Reports omit prompts, tool arguments and answers. JSON, stream JSON and ACP receive no terminal reports.

When a terminal supplies `OSC7577_TOKEN`, Ada uses [OSC 7577](https://www.superlogical.com/rex/docs/build/program-resume) to register a saved interactive session. After a restart, the terminal can reopen the conversation in its working directory without repeating your last prompt. Switching or forking a session or changing permissions with `/mode` updates the registration. `/new` and `/exit` clear it. One-shot tasks and `--no-save` sessions never register.

Rex requires a [trust rule](https://www.superlogical.com/rex/docs/customize/resume-rules#adding-a-rule) for automatic restore. For a plain `ada` launch, add this rule to Rex’s `init.lua`, replacing the example path with the absolute path of your trusted Ada executable.

```lua
rex.set("resume.trust.ada", {
  command = { "/path/to/ada", "-s", rex.match.id },
})
```

Rex matches the entire reported command in order. A custom database or `ADA_DB` adds `"--db"` and its absolute path before `"-s"`. After `rex.match.id`, include the applicable flags and values in the following order.

1. A read-only launch or session adds `"--mode", "read-only"`. An explicit `--mode ask` or a switch from `auto` or `yolo` to `ask` adds `"--mode", "ask"` unless the session is read-only. A configured default of `ask` needs no extra arguments. Ada never replays `auto` or `yolo` flags.
2. Ada preserves `--sandbox on` or `--sandbox require`, `--no-net` and `--no-plugins` when supplied on the command line.
3. Ada includes only the numeric [task limits](tasks.md#limits-and-structured-results) you supplied on the command line, in the order `--max-steps`, `--max-tools`, `--token-budget`, `--timeout-ms`, `--budget-usd`. For example, `ada --read-only --max-tools 5` adds `"--mode", "read-only", "--max-tools", "5"`. The command omits schemas, prompts and the terminal token.

Run `rex config check` and `rex config reload`. To verify the rule, send a message in Ada, then run `rex block call -b <block-id> program_resume_records` from another pane. Look for `trusted: true`.

## CI

Install Ada, provide a [key](providers.md#api-keys) through your CI secret store and check out the commit and its parent. Review the diff for secrets before sending it to the model.

```sh
git diff HEAD^ HEAD | ada --read-only --no-save --json "Review this diff for regressions" > review.json
```

Check the exit status before reading `result`. Structured and non-interactive CLI runs deny calls that require confirmation. [Read-only mode](permissions.md#permission-modes) blocks edits, main-session shell commands and MCP tool calls. Review [hooks](hooks.md#trust) and [plugins](plugins.md) separately.

## ACP

Add a local agent in your [Agent Client Protocol](https://agentclientprotocol.com) editor. Ada supports v1 and v2 preview.

```json
{ "command": "ada", "args": ["acp"] }
```

To pin a version with Node.js 22+, use `--yes` to keep npm prompts off the protocol stream.

```json
{ "command": "npx", "args": ["--yes", "ada@2.0.0", "acp"] }
```

Use the editor's model picker to switch between [providers](providers.md) with API keys, signed-in accounts and local servers. The current model comes first, even if it isn't listed in the catalog. To start new sessions with a specific model, pass `-m provider/model` after `acp` or set `ADA_MODEL` in the editor's environment. Resumed sessions keep their last model.

Choose `ask` in the editor to review edits and commands. Session approvals apply only to that session.

| Problem | Check |
| --- | --- |
| Agent fails to start | Run `ada --version` and use the executable's absolute path. |
| Missing model | Run `ada doctor models` and check the editor's environment. |
| Missing session | Open the original folder, run `ada sessions` and [check for interrupted work](tasks.md#recovery). |

## SDKs

The SDKs launch `ada acp` over stdio. Use matching client and CLI versions. For a read-only task in a Node.js project, run `npm install ada` and save this as `summary.mjs`.

```js
import { createAda } from "ada/sdk"

const client = createAda({ mode: "read-only" })
try {
  const result = await client.run("Summarize README.md")
  console.log(result.text)
} finally {
  await client.close()
}
```

Run `node summary.mjs`. Python and Go use `ada` on PATH by default. All three clients inherit the host permission mode unless you pass `mode` (`Mode` in Go). The default `auto` allows ordinary workspace edits. Choose `ask` to review edits or `read-only` to block them.

| Client | Setup | Run a task | Approve a request |
| --- | --- | --- | --- |
| Node.js | `createAda()` from `ada/sdk` | `await client.run(prompt)` | `onPermission` |
| Python 3.10+ | `uv pip install ./python` from the checkout, then `from ada import Ada` and `async with Ada() as client` | `await client.run(prompt)` | `on_permission` |
| Go | Import `github.com/miantiao-me/ada/sdk` and call `sdk.New(ctx, sdk.Options{})` | `client.Run(ctx, prompt, nil)` | `OnPermission` |

## Connect over HTTP

Use `ada serve` when trusted local clients need to share sessions or answer each other's prompts.

```sh
export ADA_SERVE_TOKEN="$(openssl rand -hex 32)"
ada serve 2323
```

The default is `127.0.0.1:2323`. Use a loopback address and a token of at least 16 characters. Use a native client with `Authorization: Bearer <token>` on every request. Ada rejects requests with an `Origin` header. Anyone with the token can start tasks and approve actions across sessions.

- Send ACP messages to `/acp` and subscribe to `/events`. Initialize once per process and use distinct outstanding request IDs across clients.
- Only the first reply to a question or approval succeeds. Later replies receive HTTP 409.
- Reconnect with `Last-Event-ID`. On HTTP 409, drop the cursor and reload the session. A new stream includes pending questions and approvals. Replay ends when the process exits.
