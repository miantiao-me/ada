# Integrations

[Connect a model](getting-started.md#first-run), then run Ada from the [command line](#cli), [CI](#ci), an [editor](#acp), an [SDK](#sdks) or a [local HTTP client](#connect-over-http).

## CLI

Run `ada` for a conversation or pass a prompt for one answer. Use `ada help` or `ada help models` to check available flags.

```sh
ada --read-only "Summarize notes.md" > summary.txt
ada --read-only --json "List the open questions" < notes.md
ada --read-only --output-format stream-json < prompt.txt
```

Results go to stdout and diagnostics to stderr. Check the exit status before reading a redirected file. A write failure reports `WriteFailed` and exits with status 1. A one-shot text reply can still succeed if a downstream pipe closes early.

| Input or output | Behavior |
| --- | --- |
| Pipe or redirect stdin | Ada reads one task. A prompt on the command line comes first, followed by stdin. |
| `ada -i` | Read one prompt or slash command per line. A failed command stops a piped script. |
| `ada -p "help"` | Send the argument as a literal prompt. Ada ignores stdin unless you add [`--steer-stdin`](tasks.md#guide-a-running-task). |
| `ada -- help` | Treat everything after `--` as prompt text. |
| `--json` or `--output-format json` | Return one object per task. Read the answer from `result`. |
| `--output-format stream-json` | Emit one JSON update per line, then the final result. |

Use `--no-save` for an in-memory session. It conflicts with `-c`, `-s` and `--db`. See [task limits](tasks.md#limits-and-structured-results) for deadlines, budgets and schemas.

### Interactive input

See [terminal shortcuts](getting-started.md#terminal-shortcuts) for drafts, images and queued messages. For drafts over 1 MiB, use `ada --prompt-file path` with a file smaller than 16 MiB.

- Give slash commands their own line. Put words before an absolute path to send it as text. Code starting with `//` or `/*` goes to the model.
- A failed session, model or permission change pauses the queue. Press Enter to send each draft or Ctrl+C to discard it.
- Questions and approvals preserve drafts. Wait for the sign-in prompt before entering a token. Ada discards text typed ahead of sign-in.
- Ctrl+O works with redirected stdout if stderr stays on the terminal.

### Terminal status and resume

Rex and other [OSC 7501](https://www.superlogical.com/rex/docs/build/program-status) terminals show when Ada is working, waiting for you or done. Ada sends status only in text mode with stderr attached to a terminal. Prompts, tool arguments and answers stay out of these reports.

Terminals that supply `OSC7577_TOKEN` can [reopen a saved conversation](https://www.superlogical.com/rex/docs/build/program-resume) in its folder after a restart. One-shot tasks and `--no-save` sessions never register. Switching or forking a session or changing `/mode` updates the registration. `/new` and `/exit` clear it.

For automatic restore in Rex, add a [trust rule](https://www.superlogical.com/rex/docs/customize/resume-rules#adding-a-rule) to `init.lua`. For a plain `ada` launch, replace `/path/to/ada` with the absolute path of your trusted executable.

```lua
rex.set("resume.trust.ada", {
  command = { "/path/to/ada", "-s", rex.match.id },
})
```

Rex matches arguments in order. For a custom database or `ADA_DB`, insert `"--db"` and its absolute path before `"-s"`. After `rex.match.id`, include the applicable arguments in this order.

1. `"--mode", "read-only"` if the launch or session is read-only. Otherwise use `"--mode", "ask"` for an explicit `--mode ask` or a switch from `auto` or `yolo` to `ask`. A configured `ask` default needs no flag.
2. `--sandbox on` or `--sandbox require`, `--no-net` and `--no-plugins` if supplied at launch.
3. Any [task limits](tasks.md#limits-and-structured-results) supplied at launch, in order of `--max-steps`, `--max-tools`, `--token-budget`, `--timeout-ms`, `--budget-usd`.

For example, `ada --read-only --max-tools 5` adds `"--mode", "read-only", "--max-tools", "5"`. Ada omits `auto` and `yolo` flags, schemas, prompts and the terminal token.

Run `rex config check` and `rex config reload`. Send a message in Ada, then run `rex block call -b <block-id> program_resume_records` in another pane. Look for `trusted: true`.

## CI

To review a commit, check out the commit and its parent. Install Ada and supply the selected model's [API key](providers.md#api-keys) through your CI secret store. Check the diff for secrets before sending it to the model.

```bash
set -o pipefail
git diff HEAD^ HEAD | ada --read-only --no-save --json "Review this diff for regressions" > review.json
```

Split diffs larger than 16 MiB, the stdin limit. With `pipefail`, either command can fail the pipeline. Read `result` only on success.

JSON and non-interactive runs deny calls that need confirmation. [Read-only mode](permissions.md#permission-modes) blocks edits, main-session shell commands and MCP tool calls. Review [hooks](hooks.md#trust) and [plugins](plugins.md) separately.

## ACP

Add a local agent in your [Agent Client Protocol](https://agentclientprotocol.com) editor. Ada supports v1 and v2 preview.

```json
{ "command": "ada", "args": ["acp"] }
```

To pin a version with Node.js 22+, use `--yes` to keep npm prompts off the protocol stream.

```json
{ "command": "npx", "args": ["--yes", "ada@2.0.0", "acp"] }
```

Switch [providers](providers.md) in the editor's model picker. The current model appears first, even if unlisted. For new sessions, pass `-m provider/model` after `acp` or set `ADA_MODEL` in the editor. Resumed sessions keep their last model.

Choose `ask` to review edits and commands. Approvals stay with the session.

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

Run `node summary.mjs`. Python and Go use `ada` on `PATH` by default.

| Client | Setup | Run a task |
| --- | --- | --- |
| Node.js | `createAda()` from `ada/sdk` | `await client.run(prompt)` |
| Python 3.10+ | Run `uv pip install ./python` from the checkout, then use `from ada import Ada` and `async with Ada() as client` | `await client.run(prompt)` |
| Go | Import `github.com/miantiao-me/ada/sdk` and call `sdk.New(ctx, sdk.Options{})` | `client.Run(ctx, prompt, nil)` |

Each run starts a new saved session. Clients inherit the host's [permission mode](permissions.md#permission-modes) unless you set `mode` (`Mode` in Go). The default `auto` allows workspace edits. In `ask` mode, your app must handle approvals. Requests are denied unless the callback returns a boolean true.

| Client | Approval callback | Disable saving | Resume a saved session |
| --- | --- | --- | --- |
| Node.js | `onPermission` | `save: false` | `await client.resumeSession(result.sessionId)` |
| Python | `on_permission` | `save=False` | `await client.resume_session(result["sessionId"])` |
| Go | `OnPermission` | `NoSave: true` | `client.ResumeSession(ctx, result.SessionID, "")` |

## Connect over HTTP

Use `ada serve` when trusted local clients need to share sessions or answer each other's prompts.

```sh
export ADA_SERVE_TOKEN="$(openssl rand -hex 32)"
ada serve 2323
```

Ada listens only on loopback (default `127.0.0.1:2323`). The token must be at least 16 characters. Anyone with it can start tasks and approve actions across sessions.

Send `Authorization: Bearer <token>` on every request. Use a native client because Ada rejects requests with an `Origin` header.

- `POST /acp` sends an ACP message. Initialize once per server process. Keep outstanding request IDs unique across clients. Only the first reply to a question or approval succeeds. Later replies receive HTTP 409.
- `GET /events` opens a server-sent event stream. Reconnect with `Last-Event-ID`. On HTTP 409, drop the cursor and reload the session. A new stream includes pending questions and approvals. Replay ends when the server exits.
