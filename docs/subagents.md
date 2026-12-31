# Sub-agents

Delegate independent questions in parallel. Each child has its own context and returns a report. Set `"subagents": "explicit"` to delegate only on request or `false` to prevent new children.

## Delegate a task

```sh
ada --profile coding -p "Ask a research agent to compare proposals in notes/. Draft a recommendation in decision.md."
```

Give the agent a question, relevant paths and the evidence you need. Built-in profiles start with a fresh conversation. Use `context: "fork"` to share the parent conversation, model and effort. The `agent` call can override effort. For longer jobs, use [background execution](#background-and-worktrees).

Check `/agents` and ask Ada to follow up by ID. A running child receives guidance at the next model step. A finished child can resume its conversation. Children use `agent_message` to ask the parent questions or report progress. Replies never grant tool access.

## Agent profiles

Save a profile as `~/.config/ada/agents/reviewer.md` or `.ada/agents/reviewer.md`. Priority runs from the latest plugin registration through project and personal files to [built-ins](tasks.md#profiles-and-workspaces).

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

The body gives the agent instructions.

| Field | Default | Meaning |
| --- | --- | --- |
| `name` | File name | Up to 64 characters from `a-z`, `0-9`, `_` and `-` |
| `description` | Required | When to use the agent |
| `tools` | Parent tools | Use a YAML list such as `[read, '*_lookup']`. Quote patterns starting with `*`. `[]` disables tools |
| `mode` | `inherit` | Permission ceiling |
| `model`, `effort` | `inherit` | Model and reasoning level for fresh conversations |
| `max_steps` | `50` | Step budget |
| `spawn` | `false` | Allow further delegation |
| `context`, `isolation`, `background` | `fresh`, `none`, `false` | Defaults for `agent` |
| `network` | `true` | Set to `false` to disable networking |

## Background and worktrees

Background reports arrive as messages. Use `/agents stop <id>` with a full ID or prefix, or `/agents stop all` for all running and queued children of this session. If a report triggers another turn during `ada -p`, the result contains the latest answer and original turn's usage and steps.

For parallel edits, assign separate files or Git worktrees. Worktree agents use branches named `ada/<id>` and report commits and diff stats. Ada retains worktrees with changes, including ignored files, and removes untouched ones.

## Permissions

Children inherit the stricter mode and can only narrow tools, write roots and network access. Approval prompts identify the requesting agent.

## Limits

- `subagent_max_parallel` defaults to 6 per process. Additional tasks queue in order. Background calls return IDs immediately.
- `subagent_max_depth` defaults to 1. Further delegation requires `spawn: true`.
- Child costs count toward the parent turn. At 80% of `budget_usd` the model can receive a wrap-up prompt. The limit blocks the next step.
- Cancelling a turn cancels children it is waiting for.

Inspect a saved child with `ada log SESSION_ID`. Parent rewinds and checkpoints include tracked child changes.
