# Sub-agents

A sub-agent is a separate agent that the main agent starts with the `agent` tool. It works in its own context, often on a cheaper model, and sends its parent a final report. It can also send progress or ask a question while it works. That keeps the main conversation small, and lets independent work run in parallel.

Ask for one in plain words ("use an explore agent to find where retries happen"), or let the model decide. Set `"subagents": "explicit"` to delegate only when you ask, or `false` to disable starting new sub-agents.

## Delegate a task

```sh
ada --profile coding -p "Ask a research agent to compare the two proposals in notes/. Use its report to draft a recommendation in decision.md."
```

Give each agent a specific question, the files it should use and what to include in its report. A fresh agent gets its task and profile instructions. A fork also receives the parent conversation. Ask for independent checks in parallel or [run a longer task in the background](#background-and-worktrees).

Ask the parent to relay a decision to a child by its agent ID. A running child receives the message at a model boundary. A finished child can continue in the same conversation. The child can use `agent_message` to send an update or ask the parent for a decision. A child question does not grant permission to perform an action.

Use `/agents` to check progress. Ask Ada to send a follow-up to the same agent if you need more detail. The report includes the agent ID, elapsed time, steps and usage. Use `ada log SESSION_ID` to inspect a saved session.

## Agent profiles

A profile is a Markdown file in `~/.config/ada/agents/` or `.ada/agents/`. Its name defaults to the file name. Project profiles override user profiles and built-ins of the same name. The latest plugin registration for a profile takes precedence. If the owning plugin unloads, Ada reloads built-in and file profiles and keeps the active profiles from other plugins.

```markdown
---
description: Reviews a diff for correctness bugs
tools: [read, grep, glob, bash]
mode: read-only
model: openai/gpt-6.2-sol
effort: low
max_steps: 30
---
Review without editing. Quote the lines you rely on.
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

The text below the settings gives the agent its instructions. Any [built-in profile](tasks.md#profiles-and-workspaces) can also run a child task. For example, a `coding` agent can use `research` to gather evidence without giving it permission to edit files.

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
- Cancelling a turn cancels the sub-agents it is waiting on.
- A sub-agent's cost is added to its parent's turn.

Sub-agents are saved as sessions linked to their parent. `ada log <child>` shows one's history, rewinding the parent also restores tracked files its sub-agents changed, and checkpoints include them.
