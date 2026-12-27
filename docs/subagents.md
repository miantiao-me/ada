# Sub-agents

A sub-agent is a separate agent that the main agent starts with the `agent` tool. It works in its own context, often on a cheaper model, and only its final report comes back. That keeps the main conversation small, and lets independent work run in parallel.

Ask for one in plain words ("use an explore agent to find where retries happen"), or let the model decide. Set `"subagents": "explicit"` to delegate only when you ask, or `false` to disable starting new sub-agents.

## The `agent` tool

| Input | Meaning |
|---|---|
| `task` | full instructions; a fresh sub-agent sees nothing else |
| `description` | 3–6 words describing the task |
| `type` | an agent profile (default `general`) |
| `effort` | reasoning effort override (`none`..`max`; default: profile or inherit) |
| `context` | `fresh` (default) or `fork` (start from a copy of the parent's conversation) |
| `background` | return at once; the report arrives later |
| `isolation` | `worktree`: work in a separate git worktree |
| `output_schema` | a JSON Schema included in the report instructions |
| `to` + `task` | send a follow-up to a sub-agent |
| `to` + `stop: true` | stop a sub-agent |

A running sub-agent receives a follow-up at the start of its next model step. For a finished sub-agent, `to` and `task` start a turn in the existing session with the current agent profile.

A completed background report can wait for the next parent prompt, even across a restart. The report stays on the branch that requested it. If Ada stops while a background job is queued or running, the next prompt reports that interruption. Check its work and use `to` with a new task to resume it explicitly.

A fork receives its first task as the result of the parent's `agent` call. That result is part of the saved history and travels with the child in a checkpoint.

Reports requested with `output_schema` include a note when the result has invalid JSON syntax.

Several `agent` calls in one step run in parallel. The report ends with a footer showing steps, elapsed time, tokens and cost:

```
[agent explore · end_turn · 14 steps · 18s · 61k in (48k cached) / 3.2k out · $0.04 · id s_18eca4…]
```

## Agent profiles

A profile is a Markdown file in `~/.config/ada/agents/` or `.ada/agents/`. Its name defaults to the file name. Project profiles override user profiles and built-ins of the same name. The latest plugin registration for a profile takes precedence. If the owning plugin unloads, Ada reloads built-in and file profiles and keeps the active profiles from other plugins.

```markdown
---
description: Reviews a diff for correctness bugs
tools: [read, bash, mcp__github__*]
mode: read-only
model: openai/gpt-6.2-sol
effort: low
max_steps: 30
---
You review; you never edit. Quote the lines you rely on.
```

| Field | Default | Meaning |
|---|---|---|
| `name` | the file name | profile identifier, up to 64 characters from `a-z`, `0-9`, `_` and `-` |
| `description` | required | when to use this agent |
| `tools` | the parent's tools | allowed tools; `*` globs work, and `[]` disables all tools |
| `mode` | `inherit` | a ceiling: `read-only`, `ask`, `auto` or `yolo` |
| `model`, `effort` | `inherit` | the model to run on |
| `max_steps` | `50` | step budget |
| `spawn` | `false` | may it start its own sub-agents |
| `context`, `isolation`, `background` | `fresh`, `none`, `false` | defaults for the `agent` tool inputs |
| `network` | `true` | `false` turns network off |

The body is added to the sub-agent's instructions. Plugins can add profiles with `ada.registerAgent`, and start sub-agents for a running session with [`ada.agents.spawn`](plugins.md#sub-agents).

Two profiles are built in:

- **`general`:** the parent's tools, permissions and model.
- **`explore`:** read-only search with `read`, `grep`, `glob`, web tools and a shell that can't write outside `$TMPDIR`. It uses the OS sandbox even when `sandbox` is off; on Windows, or without Landlock, it has no shell.

## Background and worktrees

- **Background** sub-agents keep running while the main agent works. Their reports arrive as messages when they finish. Use `/agents` to list them, `/agents stop <id>` with a full ID or prefix to stop matching sub-agents, or `/agents stop all` to stop every running and queued sub-agent of the current session.
- **Worktree** sub-agents work in a new git worktree on branch `ada/<id>`. The report lists its commits and diff stat. Ada keeps worktrees with changes, including ignored files, and removes untouched worktrees. Use worktrees, or separate files, for sub-agents that write in parallel.

If a background agent's report starts another turn during `ada -p`, the final result contains the latest assistant answer and the original turn's usage and step count.

## Permissions

A sub-agent can never have more access than its parent. Its mode is the stricter of the parent's mode and the profile's `mode`, and its tools, write roots and network can only narrow.

Approvals from sub-agents show up in the same place as yours, labelled with the agent:

```
[explore · find retry logic] bash: rg -n backoff src/
```

## Limits

- `subagent_max_parallel` (default 6) caps how many run at once across sessions in one Ada process. Extra sub-agents wait in the order they were queued. Background calls return their agent ID even while queued.
- `subagent_max_depth` (default 1) stops sub-agents from starting their own, unless a profile sets `spawn: true`.
- `budget_usd` stops the next step once the cost reaches the limit. Sub-agents count the cost of active parent turns and completed children. After spending 80% of the budget, the model gets one wrap-up prompt if the turn continues.
- Cancelling a turn (Esc twice) cancels the sub-agents it is waiting on.
- A sub-agent's cost is added to its parent's turn.

Sub-agents are saved as sessions linked to their parent. `ada log <child>` shows one's history, rewinding the parent also restores files its sub-agents changed, and checkpoints include them.
