# Integrations

Run Ada as a child process. An ADE can keep it open over ACP. Shell scripts and CI jobs can run one task per process. Both interfaces use the same tools, session store and permission rules.

## CLI

```sh
ada -p "Summarize the latest changes" --output-format json
ada --prompt-file - --output-format stream-json < prompt.txt
```

Read the result from stdout. JSON mode returns a single result. Streaming mode writes one JSON object per line and ends with the result. Keep stderr separate for diagnostics. Use `--no-save` for an in-memory session.

## Node.js SDK

Install `ada` with npm on Node.js 22 or newer. The `ada/sdk` entry point uses the same platform binary as the CLI. One client owns one ACP connection.

```js
import { createAda } from "ada/sdk"

const ada = createAda({ mode: "read-only" })
try {
  const result = await ada.run("Summarize the changes")
  console.log(result.text)
  const session = await ada.resumeSession(result.sessionId)
  for await (const event of session.prompt("Which tests cover them?")) {
    if (event.type === "text") process.stdout.write(event.text)
  }
  await session.close()
} finally {
  await ada.close()
}
```

Use `ada.createSession({ cwd, model })` for a new conversation and `ada.listSessions()` for saved conversations in the workspace. A resumed session exposes `interrupted` if its last prompt was interrupted. Pass `{ signal }` to `run` or `prompt` to abort a request, or call `session.cancel()`. Cancellation stops the session’s background agents and waits for them to finish before the stream ends. A prompt yields text, tool updates, usage and a final stop reason.

The connection defaults to `ask`. To approve an individual request, supply an `onPermission(request)` callback that returns `true`. Missing callbacks and exceptions deny approval. Choose `save: false` for an in-memory store, or `binary` for a local Ada executable.

## CI

Set a [provider key](providers.md) in your CI secret store. Check out the commit and its parent. Send the diff with the review instructions and save the result as a job artifact.

```sh
printf '%s\n' 'Review this diff for regressions.' > review.txt
git diff HEAD^ HEAD >> review.txt
ada --read-only --no-save --prompt-file - --output-format json < review.txt > review.json
```

Check Ada's exit status before reading the `result` field. Use [read-only mode](permissions.md) to deny writes, shell commands and MCP calls. Structured output never pauses for interactive approval.

## ACP

Configure your client to launch this process and keep stdin and stdout open for JSON-RPC messages.

```json
{ "command": "ada", "args": ["acp"] }
```

To launch a pinned version without a global installation, use `npx` with Node.js 22 or later. The `--yes` option keeps the install prompt off the protocol stream.

```json
{ "command": "npx", "args": ["--yes", "ada@2.0.0", "acp"] }
```

`ada acp` speaks [ACP](https://agentclientprotocol.com) over stdio, for editors and other clients: v2 (schema `v2.0.0-beta.4`) and v1 (schema `v1.22`). `initialize` picks the version the client asks for.

- **Methods:** `initialize`, `session/new`, `session/list`, `session/resume`, `session/close`, `session/prompt`, `session/cancel`, `session/set_config_option` (`model`, `mode`, `effort`, and `fast` on models that have it) and `$/cancel_request`.
- **Workspaces.** Use the same absolute `cwd` in `session/new` and `session/list` to see up to 200 recent sessions in that workspace. The session keeps the path you send, including a symlink. You can open a session before the workspace exists.
- **Settings.** The model selector shows the current model and up to 40 others from its provider. A model change applies to the next prompt and leaves the effort and fast settings in place. Usage reports show the selected model's context limit, including after a custom command that uses a different model. Permission changes apply to all sessions on the ACP connection, including tools dispatched during a turn.
- **Extensions:** `_ada/cancel_tree`, `_ada/tree`, `_ada/rewind`, `_ada/models`, `_ada/checkpoint/export` and `_ada/checkpoint/import`. The `tree` field contains the event tree as text. Pass `eventId` to rewind the session that owns the event. The result includes its `sessionId` and updated `head`. Each model in `_ada/models` has `modelId`, `name`, `api` and `context`. Pass the exported document as the `checkpoint` parameter and optionally include `cwd` to move the session to another workspace.
- **Prompts** accept text, images, audio and resources. Slash commands are advertised as `availableCommands`. When a client opens a session, the supplied `cwd` sets the project used to discover MCP prompts. A resumed session defaults to its saved directory.
- **Queued prompts.** Prompts sent to a busy session start in arrival order after the current turn. `$/cancel_request` removes a queued prompt by `requestId`. `session/cancel` stops the current turn and drops the queue. Use `_ada/cancel_tree` with `sessionId` to also stop background agents and wait for the session to become idle.
- **Reconnecting.** Use the full `sessionId` from `session/new` or `session/list`. Resume a v2 session with `replayFrom: {"type": "start"}` to replay its current branch. You can replay the history, continue chatting and use HTTP MCP prompts while the workspace link is unavailable. Relative file paths still use the saved workspace. History replay returns the text of saved user messages. The model can still use the saved attachments when you continue the session. The prompt's `messageId` is returned after it is saved. Retry with the same `idempotencyKey` to recover the original ID.
- **Interruptions.** A resumed session with an interrupted prompt includes `_meta.interrupted: true`. Inspect the workspace before retrying tools whose outcome is unknown.
- **Approvals** arrive as `session/request_permission`. File edits include a diff, and shell requests include the command and working directory. Clients with sub-agent support receive approvals on the session that requested them.
- **MCP servers** in `session/new` and `session/resume` (`mcpServers`, `stdio` and `http`) belong to that session and its sub-agents, alongside the `mcp.json` servers. A list replaces the client-provided servers. Calls already in progress finish on their existing connections. Send an empty list to remove the servers, or omit `mcpServers` or send `null` to keep them. Client-provided stdio servers start in the request's `cwd`, using the original path spelling. When resuming a session, omit `cwd` to use the saved session directory. Set `cwd` to `""` to use Ada's launch directory. File tools use the saved session directory. Sessions that send the same server from the same `cwd` share one process. Ada stops the process when no session uses it and its active calls have finished. Their `env` and `headers` values are redacted like any credential. Names use `[A-Za-z0-9-]`, with other characters converted to `-`. Names used twice in the list or already taken by that directory's `mcp.json` are refused with `-32602`.
- **Sub-agents** are ACP child sessions, announced with `subagent_update`. A child only accepts `session/cancel`.
- **Titles** arrive as `session_info_update`: the first line of the first message right away, then a short title written by a small model (see `titles` in [Configuration](configuration.md)).

### v1

v1 clients get the same sessions, tools and approvals, in v1's shape:

- **Methods:** `initialize`, `authenticate`, `session/new`, `session/load`, `session/list`, `session/resume`, `session/close`, `session/prompt`, `session/cancel`, `session/set_mode`, `session/set_config_option` and the `_ada/*` extensions.
- **Authentication:** `initialize` advertises `ada` (configured credentials: API keys from environment variables, config or OS keychain, or an existing `ada login` subscription) in `authMethods`, and when the client advertises terminal auth (`auth.terminal: true` or `_meta["terminal-auth"]: true`), also `login-codex` and `login-grok` (`type: "terminal"`, `args: ["login", "codex"|"grok"]`). Call `authenticate` with `methodId: "ada"` to use configured credentials. For subscription sign-in, launch the advertised command in a terminal.
- **Prompts** answer `{stopReason}` when the turn ends; a failed turn is a JSON-RPC error and a cancelled one answers `cancelled`. There is no `state_update`.
- **History:** `session/load` replays the current branch as chunks and tool calls before it answers; `session/resume` does not replay.
- **Modes:** the permission modes (`ask`, `auto`, `yolo`, `read-only`) are also session `modes`, kept in step with the `mode` config option.
- **Approvals:** the tool call is sent as `pending` first, then `session/request_permission` refers to it.
- **Sub-agents** appear as child sessions only when the client advertises `subagents`. Otherwise their approvals are asked on the root session and their other updates are not sent; the parent's `agent` tool call carries the report. Notices are sent only when the client advertises `session.notices`.
- **MCP servers** in `session/new`, `session/load` and `session/resume` work as above (a load with a list replaces the session's servers). A stdio server has no `type` in v1; `sse` servers are refused (`mcpCapabilities` advertises `http` only).

## SDK tools and events

The SDKs speak ACP v2 over a local process's standard streams. Use an Ada executable built from the same checkout for these extensions. A client can manage multiple sessions. Each session accepts one active SDK prompt.

```js
import { createAda } from "ada/sdk"

const client = createAda({
  tools: {
    stock: {
      description: "Read the current stock count",
      inputSchema: { type: "object", properties: { sku: { type: "string" } }, required: ["sku"] },
      execute: async ({ sku }) => inventory.lookup(sku)
    }
  },
  onPermission: request => request.subject.toolCall?.name === "stock"
})
const unsubscribe = client.subscribe(event => console.log(event))
try {
  const result = await client.run("Check stock for SKU 42", {
    task: { max_tools: 4, schema: { type: "object", required: ["count"] } }
  })
  console.log(JSON.parse(result.text))
} finally {
  unsubscribe()
  await client.close()
}
```

Supply your own `inventory.lookup` implementation. Tool inputs are checked against the registered schema. Node.js passes integer literals outside the safe integer range as `bigint` and accepts `bigint` in tool results and schemas. Go preserves JSON numbers as `json.Number`. Tool handlers execute in your application with its permissions. Validate access to business data in the handler. Callbacks can have side effects that file rewind cannot reverse.

## Python SDK

Install the local package with `uv pip install ./python` from the checkout. The async client uses Python 3.10+ and an `ada` binary on PATH or the `binary` option.

```python
import asyncio
from ada import Ada

async def main():
    async with Ada(mode="read-only") as client:
        stop = client.subscribe(print)
        result = await client.run("Summarize notes.md", task={"timeout_ms": 60000})
        print(result["text"])
        session = await client.resume_session(result["sessionId"])
        async for event in session.prompt("Which decisions are still open?"):
            print(event)
        await session.close()
        stop()

asyncio.run(main())
```

Use `create_session`, `list_sessions` and `resume_session` on the client. Sessions expose `id`, `interrupted`, `prompt`, `recover`, `steer`, `export`, `cancel` and `close`. Pass `tools` as a dictionary of `description`, `input_schema` and `execute(input, session_id)`. Async handlers and `on_permission` are supported.

## Go SDK

Import `github.com/miantiao-me/ada/sdk` from the local module. Set `Options.Binary` to select an executable outside PATH.

```go
client, err := sdk.New(ctx, sdk.Options{Mode: "read-only"})
if err != nil { return err }
defer client.Close()
unsubscribe := client.Subscribe(func(e sdk.Object) { log.Print(e) })
defer unsubscribe()
result, err := client.Run(ctx, "Summarize notes.md", sdk.Object{"timeout_ms": 60000})
if err != nil { return err }
fmt.Println(result.Text)
```

Use `CreateSession`, `ListSessions` and `ResumeSession` to manage sessions. `Session.Prompt` and `Session.Recover` accept a context, task options and a stream callback. `Steer`, `Export`, `Cancel` and `Close` operate on that session. Register `Options.Tools` with `sdk.Tool` and supply `Options.OnPermission` to approve individual requests. Return quickly from subscription callbacks.

## Event subscriptions

Subscriptions receive `task` transitions and `update` notifications across the connection, keyed by `sessionId`. Task states are `running`, `waiting_permission`, `completed`, `budget`, `cancelled` and `failed`. Individual turns can finish while background agents continue. A successful task completes after its automatic reports. Wait for the prompt stream to finish before closing a session. The `update` payload carries the ACP update, including notices, messages, tool activity and usage.

A custom ACP client can request `_meta.taskEvents` and pass `_meta.tools` during `initialize`. Each tool definition supplies `name`, `description` and `inputSchema`. Reply to `_ada/tool` with `content` and optional `isError`. Ada sends `$/cancel_request` with the matching `requestId` when the tool is cancelled or times out. `_ada/task` is a notification. Send `_ada/steer` with `sessionId` and `text` or `_ada/export` with `sessionId` and `format`. Send task options as `_meta.task` on `session/prompt`. For recovery set `_meta.recover` to true and supply a single empty text block.

Host tools should stop work promptly when cancelled. Node.js passes an `AbortSignal` as `context.signal`. Go cancels the handler's context. Python cancels the asynchronous handler task. Synchronous work already running may still finish. Check cancellation before starting an external operation.
