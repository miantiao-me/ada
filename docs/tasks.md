# Tasks

Run Ada in any folder. A Git repository is optional.

```sh
ada --profile research -p "Find the source of each estimate in the project notes"
ada --workspace ../reports -p "Compare sales.csv with ../reports/forecast.csv"
```

## Profiles and workspaces

| Profile | Default access |
| --- | --- |
| `tiny` | Answer from supplied text without tools. |
| `research` | Read files, search the web and history, and use Codemode. Read-only with no shell. |
| `coding` | Edit files, run commands, use Codemode and delegate work. |
| `general` | Inherit tools and permissions. Default for new sub-agents. |
| `explore` | Search code read-only with a sandboxed shell where supported. |

A profile sets the agent’s tools and approach. The permission mode limits which actions it may take. Use `/status` to check the effective settings and `/tools` to list tools. When you continue a session, Ada uses its saved profile unless you select a profile or set a new default. Saved tool and delegation restrictions still apply. Use `/new` for a fresh session with the current defaults. [Plugin settings](plugins.md#official-plugins) can extend `tiny` or `research`. Parent limits and permissions still apply.

Use `--profile NAME` with any [agent profile](subagents.md#agent-profiles). It can set the model, effort and step limit and restrict tools, permissions and network access. Review project profiles first because they override personal profiles.

Each `--workspace DIR` adds a **writable** root visible to the model, file tools and sandboxed commands. Relative paths still use the original directory. Add `--read-only` to block edits.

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

Ada retries each model up to `max_retries` times (default and maximum 7), then tries unused fallbacks in order. For one attempt, set `max_retries` to 0 and `fallback` to `[]`.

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

A prompt shares limits with children and automatic follow-ups. The tighter step and cost limits apply. Usage is counted at step boundaries, so one request can exceed a budget. A deadline cancels local work and cannot undo remote actions.

With `--timeout-ms`, Ada tells the model the time budget. Between steps it reminds the model to finish and verify the work when 30% and 10% remain. If a step crosses both thresholds, only the more urgent reminder applies. A long request or tool call can still reach the deadline before the next reminder.

```sh
ada --schema '{"type":"object","required":["summary"],"properties":{"summary":{"type":"string"}}}' -p "Summarize notes.md"
```

Ada waits for delegated work and validates one complete document. Keep schema references local. Mismatches fail the request. Text mode writes the document to stdout. `--output-format json` stores it as a string in `result`.

## Guide a running task

While Ada works in the [interactive CLI](integrations.md#cli), type a correction such as `Use the 2025 figures` and press Enter. The current request or tool can finish. Ada passes your instructions through `user_prompt` hooks and sends them on the next model call within the current task’s limits. If the model has proposed tools that have yet to start, Ada asks it to reconsider the plan first.

Press Ctrl+Enter or Ctrl+J to queue a separate turn with its own limits. Ada also queues an Enter submission if the task has already closed input for its final allowed request.

For scripts, run `ada -p "Analyze sales.csv" --steer-stdin` and send one instruction per line. Input closes before the final allowed request. Interactive approvals are unavailable. An ordinary ACP prompt queues a separate turn.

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
