# Integrations

[Connect a model](getting-started.md#first-run) before using the [CLI](#cli), [CI](#ci), an [ACP editor](#acp) or an [SDK](#sdks).

## CLI

```sh
ada --read-only "Summarize notes.md" --json
ada --output-format stream-json < prompt.txt
```

Use `ada help` or `ada help models` to see available commands and flags. A positional prompt such as `ada "Summarize notes.md"` runs one task. Use `ada -p "help"` or `ada -- help` to send literal text that looks like a command. After `--`, every argument is part of the prompt.

In a terminal, `ada` opens a conversation. When input is piped or redirected, Ada reads it as a single task. A positional prompt goes before that input. Use `ada -i` for one prompt or slash command per line. With piped input, a failed CLI command stops the script before the next line runs. `-p` takes its prompt from the argument and leaves stdin available for `--steer-stdin`.

Read stdout for results and stderr for diagnostics. `--json` is shorthand for `--output-format json` and returns one object per task. `stream-json` emits one update per line followed by the result. Use `--no-save` for an in-memory session. See [task limits](tasks.md#limits-and-structured-results) for deadlines, budgets and schemas.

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
