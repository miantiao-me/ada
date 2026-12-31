# Tasks

Choose a [profile](#profiles-and-workspaces) to limit tools, [set a deadline](#limits-and-structured-results) or [guide a running task](#guide-a-running-task).

## Profiles and workspaces

```sh
ada --profile research "Find the source of each estimate in the project notes"
ada --read-only --workspace ../reports "Compare sales.csv with ../reports/forecast.csv"
```

Each `--workspace DIR` adds a **writable** folder for file tools and sandboxed commands. Use `--read-only` to block edits. Relative paths still start in the original folder.

| Profile | Default access |
| --- | --- |
| `tiny` | Answer from supplied text without tools. |
| `research` | Read files, search the web and history, and use Codemode. Read-only with no shell. |
| `coding` | Edit files, run commands, use Codemode and delegate work. |
| `general` | Inherit tools and permissions. Default for new sub-agents. |
| `explore` | Search code read-only with a sandboxed shell where supported. |

Check `/tools` for available tools and `/status` for the current profile and [permissions](permissions.md). [Plugins](plugins.md#official-plugins) can extend `tiny` and `research` within the parent’s limits.

- Select a [custom profile](subagents.md#agent-profiles) with `--profile NAME`. Project profiles override personal profiles of the same name.
- Resuming a session keeps its profile unless you select another or set a new default. Saved tool and delegation restrictions still apply. Use `/new` to start fresh.

## Model routing

Run `ada models` to find IDs, then set routes in `~/.config/ada/config.json`. Any provider you select may receive your conversation.

```json
{
  "model_routes": {
    "main": "deepseek/deepseek-flash",
    "auxiliary": "openai/gpt-6.2-sol",
    "vision": "anthropic/claude-opus-5-5",
    "decision": "typesafeai/jev",
    "fallback": ["openai/gpt-6.2-sol"]
  },
  "task": { "max_steps": 40, "max_tools": 25, "timeout_ms": 180000 }
}
```

| Role | When used |
| --- | --- |
| `main` | Default for tasks. Override with `-m`. |
| `auxiliary` | Titles and context summaries. |
| `vision` | Requests with visible images, including tool results. |
| `decision` | [Permission reviews](permissions.md#auto-mode) and [plugin decisions](providers.md#protocol-plugins). Overrides `auto_mode.model`. |
| `fallback` | Ordered alternatives for temporary network, timeout, rate limit or server errors. |

For temporary errors, Ada retries each model up to `max_retries` times (default and maximum 7), then tries the next fallback. Set `max_retries` to `0` and `fallback` to `[]` to disable both. Empty or truncated replies and context overflows can still trigger another request.

Switching stops after text or reasoning appears. Authentication failures, context overflows and permission reviews skip fallback. Ada never replays a tool call when switching. A successful fallback lasts for this task. Resuming keeps the original selection.

## Limits and structured results

| CLI option | Task field | Scope |
| --- | --- | --- |
| `--max-steps` | `max_steps` | Model steps |
| `--max-tools` | `max_tools` | Tool dispatches, including nested calls |
| `--token-budget` | `max_tokens` | Cumulative input and output tokens, separate from the per-request `max_tokens` in the top-level config |
| `--timeout-ms` | `timeout_ms` | Elapsed time for the prompt |
| `--budget-usd` | `budget_usd` | Estimated spend for priced models |
| `--schema` | `schema` | JSON Schema for the final answer |

For a two-minute summary with a required `summary` field, run this in a POSIX shell.

```sh
ada --read-only --timeout-ms 120000 \
  --schema '{"type":"object","required":["summary"],"properties":{"summary":{"type":"string"}}}' \
  "Summarize notes.md"
```

- Ada waits for delegated work and validates the final document. Keep schema references local. A mismatch fails the task. Text mode writes the document to stdout. `--json` stores it as a string in `result`.
- Children and automatic follow-ups share the prompt's limits. The tighter step and cost limits apply. Ada checks usage between steps, so one request can exceed a budget.
- Ada reminds the model to wrap up as the deadline approaches. A long call can still time out. Cancellation stops local work but cannot undo remote actions.

## Guide a running task

- **Enter** guides the current task within its existing limits. The current request or tool can finish. Ada runs `user_prompt` hooks, then sends your guidance on the next model call and asks the model to reconsider tools that haven't started.
- **Ctrl+Enter** or **Ctrl+J** queues a new turn with fresh limits. Use this for text over 64 KiB. Ada also queues messages during `/compact` or once input closes for the final request. See [terminal shortcuts](getting-started.md#terminal-shortcuts).
- **Scripts** can send one instruction per line with `ada -p "Analyze sales.csv" --steer-stdin`. Input closes before the final allowed request. Interactive approvals are unavailable. An ordinary [ACP prompt](integrations.md#acp) queues a separate turn.

## Questions and waits

Enter a choice number, comma-separated choices or your own answer. An empty line cancels. Replies become part of the conversation, so keep credentials out.

A saved task can pause for input or a timer. Inspect questions and deadlines with `ada waits --json`.

```sh
ada waits
ada -s SESSION_ID -p "Use the second option and keep the existing names."
ada --recover -s SESSION_ID
```

Reply to resume immediately or recover after a timer expires. Clients with automatic wake-up can resume open sessions. Saved waits survive restarts and count toward the deadline. `--no-save` cannot preserve a wait across runs.

## History and reuse

Ask Ada to use `history_search` for exact messages or tool results on the active branch after [compaction](tools.md#context). Summaries keep recent instructions and event IDs.

Enable `cache_reads` to reuse small text files within a turn only if edits reliably change file size or modification time.

## Recovery

After an unexpected exit, inspect the last tool's effects and run `ada --recover -s SESSION_ID`. Ada checks the branch and process lock, then claims the interrupted prompt once. Its profile, tool restrictions, sandbox, network limits, deadline and recorded usage carry over.

- With no interfering hooks, Ada can retry unfinished `read`, `grep`, `glob` and `history_search` calls.
- An unknown write, command or external result prevents automatic recovery. Verify the outcome before sending a fresh prompt.
- Rewind, expanded writable workspaces or conflicting tools invalidate recovery. Normal cancellation ends the task.

Use `ada sessions --live` to check active tasks or set up [notifications](hooks.md).
