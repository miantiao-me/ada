# Integrations

Use the [CLI](#cli) for a single task, [CI](#ci) for a repeatable check or [ACP](#acp) to keep a conversation open in your editor. [Connect a model](getting-started.md#first-run) before you start.

## CLI

```sh
ada --read-only -p "Summarize notes.md" --output-format json
ada --prompt-file - --output-format stream-json < prompt.txt
```

Read the answer from stdout and keep stderr separate for diagnostics. Choose `json` for one result object or `stream-json` for one update per line followed by the result. Use `--no-save` for an in-memory session. To limit time, cost or the shape of the answer, see [task limits](tasks.md#limits-and-structured-results).

## CI

Install Ada on the runner and set a [provider key](providers.md#api-keys) in your CI secret store. Check out the commit and its parent. This example sends the diff to your model for review. Check the diff for sensitive data first.

```sh
printf '%s\n' 'Review this diff for regressions.' > review.txt
git diff HEAD^ HEAD >> review.txt
ada --read-only --no-save --prompt-file - --output-format json < review.txt > review.json
```

Check the exit status before reading `result` from `review.json`. Structured output denies calls that need interactive approval. [Read-only mode](permissions.md#permission-modes) blocks file edits, shell commands in the main session and MCP tool calls. Review [hooks](hooks.md#trust) and [plugins](plugins.md) before running Ada on an unfamiliar project.

## ACP

In an editor that supports the [Agent Client Protocol](https://agentclientprotocol.com), add Ada as a local agent. Set the command to `ada` and the single argument to `acp`. If the editor accepts JSON, use this entry.

```json
{ "command": "ada", "args": ["acp"] }
```

To launch a pinned version without a global installation, use `npx` with Node.js 22 or later. The `--yes` option keeps the install prompt off the protocol stream.

```json
{ "command": "npx", "args": ["--yes", "ada@2.0.0", "acp"] }
```

Open your project and start a conversation. Choose the model and permission mode in the editor if it offers those controls. In `ask` mode you can review diffs and commands before approving them. A permission change applies to the selected session. Choose session approval to allow the same operation until you close that session.

- **Ada does not start.** Run `ada --version` in a terminal. If it works there, put the absolute path to the executable in the editor's command field.
- **The model is missing.** Run `ada doctor models`. Check that the editor can access the same credentials as your shell.
- **A session is missing.** Open the original project directory and check `ada sessions`. If a task was interrupted, inspect its last changes before you [resume it](tasks.md#recovery).

Ada supports ACP v1 and v2 preview. Available controls depend on the editor. Applications can also use the Node.js, Python and Go SDKs to run tasks, follow session updates and handle approvals.

## Connect over HTTP

Use `ada serve` to share one running Ada process between trusted local clients that support ACP over HTTP. For example, a command-line client can start a task and a second client can answer its questions. For editors that launch Ada themselves, keep using `ada acp`.

```sh
export ADA_SERVE_TOKEN="$(openssl rand -hex 32)"
ada serve 2323
```

Omit the port to use the default `127.0.0.1:2323`. For a different loopback address, pass the full address, for example `ada serve '[::1]:2323'`.

Give the token only to clients you trust with every session on this listener. Anyone with it can start work and approve actions. The listener accepts loopback addresses only. Each request needs `Authorization: Bearer <token>`. Use a native client. Ada rejects requests carrying an `Origin` header.

Configure the client to send ACP messages to `http://127.0.0.1:2323/acp` and subscribe to `http://127.0.0.1:2323/events`. Initialize once per server process. All clients share that connection and must use distinct outstanding request IDs. Only the first answer to a question or approval is accepted. Later replies receive HTTP `409`. A disconnected event viewer can reconnect with `Last-Event-ID`. If the server returns `409`, reconnect without the cursor and reload the session. A fresh stream includes outstanding questions and approvals. The replay buffer lives only for the current process.
