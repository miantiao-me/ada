# Tasks

Run a task in a folder containing your notes, data, documents or code. A Git repository is optional.

```sh
ada --profile research -p "Find the source of each estimate in the project notes"
ada --workspace ../reports -p "Compare sales.csv with ../reports/forecast.csv"
ada --schema '{"type":"object","required":["summary"],"properties":{"summary":{"type":"string"}}}' -p "Summarize notes.md"
```

## Profiles and workspaces

| Profile | Tools and limits |
| --- | --- |
| `tiny` | Start with no tools and a short instruction. Useful for questions about text you provide. |
| `coding` | Read, search and edit files, run commands, use Codemode and delegate work under the current permissions. |
| `research` | Search and read local files, look up web sources and history, and combine results with Codemode. Read-only, with no shell by default. |
| `general` | Inherit available tools and permissions. The default for a new sub-agent. |
| `explore` | Inspect a codebase with read-only search and a sandboxed shell where supported. |

```sh
ada --profile tiny --no-plugins -p "Give me three names for a photo album"
ada --profile coding -p "Ask a research sub-agent to find the API contract, then update the tests"
ada --profile research -p "Compare the release notes and cite each source"
```

Without a profile, the main agent has access to all enabled tools. [Plugin settings](plugins.md#official-plugins) can add tools to `tiny` or `research`. Permissions and parent restrictions still apply. A model is required for every profile.

Use `--profile NAME` to apply an [agent profile](subagents.md#agent-profiles) to the main task. For example, save the following in `~/.config/ada/agents/proposals.md` and run `ada --profile proposals -p "Compare the proposals"`.

```markdown
---
description: Compare documents and identify missing evidence
mode: read-only
tools: [read, grep, glob, tool_search, history_search]
max_steps: 20
---
Cite the file and section for each conclusion. Flag conflicting figures.
```

A profile can narrow the tools, permissions, network access and step limit. Its model and effort apply to this task. Project profiles take precedence over user profiles with the same name. Review project instructions before using them.

Repeat `--workspace DIR` to add writable roots. The original working directory remains the base for relative paths. The model sees the additional roots, and file tools and sandboxed commands can use them under the usual permission rules. This grants write access to those directories. Use `--read-only` for research.

## Model routing

Set the roles you need in `~/.config/ada/config.json`. Use model IDs available from `ada models`.

```json
{
  "model_routes": {
    "main": "deepseek/deepseek-flash",
    "auxiliary": "openai/gpt-6.2-sol",
    "vision": "anthropic/claude-opus-5-5",
    "decision": "typesafeai/jev",
    "fallback": ["openai/gpt-6.2-sol", "anthropic/claude-opus-5-5"]
  },
  "cache_reads": true,
  "workspaces": ["/path/to/reports"],
  "task": { "max_steps": 40, "max_tools": 25, "max_tokens": 100000, "timeout_ms": 180000 }
}
```

| Role | When Ada uses it |
| --- | --- |
| `main` | Default model for tasks. You can still select a model with `-m`. |
| `auxiliary` | Session titles and context summaries. |
| `vision` | Model requests with images in the visible conversation, including images returned by tools. |
| `decision` | [Automatic permission reviews](permissions.md#auto-mode) and [plugin decisions](providers.md#protocol-plugins). Takes precedence over `auto_mode.model`. |
| `fallback` | An ordered list of alternatives for transient network errors, timeouts, rate limits and server failures. |

Ada tries the fallback list in order and skips models already tried. A successful fallback handles the rest of the task. Resuming the session keeps the original model selection. Omit `fallback` or set it to `[]` to disable switching.

Ada stops switching once the model emits text or reasoning. Authentication errors and context overflows do not trigger a switch. Each provider you list can receive the task context. Choose providers that can handle that data. Switching models never replays a tool call. Permission reviews use their own model and stay outside this list.

Ada retries temporary failures on the same model before trying a fallback. Set `"max_retries": 2` in your user settings for up to three requests per model, including the initial attempt. Set it to `0` to disable retries. The default and maximum are seven retries. The limit applies separately to each model. Remove the fallback list as well if you need a single attempt at one endpoint.

## Limits and structured results

| CLI option | Task field | Scope |
| --- | --- | --- |
| `--max-steps` | `max_steps` | Model steps |
| `--max-tools` | `max_tools` | Tool dispatches, including nested calls |
| `--token-budget` | `max_tokens` | Cumulative input and output tokens, separate from the per-request `max_tokens` in the top-level config |
| `--timeout-ms` | `timeout_ms` | Elapsed time for the prompt |
| `--budget-usd` | `budget_usd` | Estimated spend for priced models |
| `--schema` | `schema` | JSON Schema for the final answer |

A task shares its limits and deadline with sub-agents and their automatic follow-up turns. Token and cost limits use reported usage at step boundaries. A single model request can exceed the remaining allowance. The deadline cancels local work and cannot undo a remote operation. A separate prompt, including recovery, starts a fresh budget. The tighter configured step and cost limits apply.

For structured answers, Ada waits for delegated work in the foreground, joins any output fragments and publishes one validated JSON document. Schema references must resolve within the document. A schema mismatch fails the request. In `--output-format json` the validated JSON document is a string in `result`. In text mode stdout contains the document itself.

## Guide a running task

Use `ada -p "Analyze sales.csv" --steer-stdin` and send additional instructions one line at a time on stdin. Input is reserved for guidance, so interactive approvals are unavailable. Guidance passes through the same `user_prompt` hooks as a new prompt and takes effect at the next model boundary. Ada stops accepting guidance before the last permitted model request. An operation already in progress may finish. A busy session's ordinary ACP prompt still queues a separate turn.

## Questions and waits

When Ada asks for input, enter a number or type your own answer. For a multiple-choice question that allows several answers, separate them with commas. An empty line cancels the question. Never type a password or API key into an answer. Questions and answers become part of the conversation.

Without an interactive terminal or a client that handles questions, a saved task can pause with `waiting`. A task can also pause until a specified time. Use `ada waits` to see pending tasks or `ada waits --json` to read their questions and deadlines.

```sh
ada waits
ada -s SESSION_ID -p "Use the second option and keep the existing names."
ada --recover -s SESSION_ID
```

Send a reply to resume immediately, or use the last command once a timer is due. A client that enables automatic wake-up can resume timers while the session is open. If Ada exits, the wait stays on disk. Reopen the session in that client or run the recovery command. Waiting counts toward the original deadline. A task started with `--no-save` cannot pause across runs.

## History and reuse

Ask Ada to look up an earlier message or tool result in the current conversation. It can use `history_search` to find details from the active branch even after [compaction](tools.md#context). The summary carries recent user instructions and corrections with their original event IDs. Ask Ada to retrieve the original message when exact wording matters.

Enable `cache_reads` to reuse small text files read more than once in a turn. Leave it off if other tools can change file contents without changing the size or modification time.

## Recovery

Use `ada --recover -s SESSION_ID` after an unexpected process exit. Ada checks the current branch and the prior process lock, claims the interrupted prompt once, and continues with the saved conversation and tool results. It restores the saved profile and task constraints, including network, sandbox and tool restrictions. Recovery refuses expanded writable workspaces or conflicting tool lists. Moving the session head with rewind invalidates recovery, even when you keep file changes. The original deadline and recorded usage still count. Ada can repeat an unfinished `read`, `grep`, `glob` or `history_search` when no tool hooks can change the operation. If a write, shell command, external tool or other action has no recorded outcome, inspect its effects before sending a new prompt. Ada refuses automatic recovery in that case. Normal cancellation ends the task.

Use [notification hooks](hooks.md) for local approval and completion notifications. Use `ada sessions --live` to see which tasks are still running.
