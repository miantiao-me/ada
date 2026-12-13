# Ada design with Go and MoeJS

[README](README.md) covers installation and everyday use. This document covers the implementation behind the CLI and ACP interfaces.

| Area | Design |
| --- | --- |
| Binary | The CLI builds with `CGO_ENABLED=0`. It includes the Go runtime, SQLite and MoeJS. |
| Initial tool set | A root turn normally starts with `read`, `write`, `edit`, `bash`, `grep`, `glob`, `agent`, `tool_search` and `codemode`. Skills contribute to the system prompt. |
| JavaScript | A MoeJS runtime owns each plugin's state. A separate runtime runs each Codemode call. |
| Guest I/O | Host functions mediate access to tools, model calls and network requests. The Go kernel applies the policy for the active scope. |
| Concurrency | Root turns on different sessions and queued or active sub-agents share a kernel. Each session has one active turn at a time. |

## Process boundary

The host owns the interface and starts Ada as a child process. An ADE keeps `ada acp` running as a JSON-RPC server over stdio. A shell script or CI job can run one task, consume stdout and check the exit status. Neither interface requires a listening port.

The kernel applies the same capability checks to plugins, sub-agents and root tool calls. When enabled, the OS sandbox also constrains child processes.

## Three layers: clients, kernel, execution planes

```text
clients      CLI (one-shot, line input, JSON streams) · ACP v1/v2 over stdio
                                    │
kernel       sessions and turns · SQLite event tree · model streams
             permissions and approvals · credentials · process supervision
                                    │
planes       MoeJS plugin isolates  │ Codemode isolates  │ OS sandbox
             Go MCP client          │ awaited host calls │ shells and stdio MCP
```

- **Clients.** [`src/cli`](src/cli) reads one prompt, a prompt file or a sequence of lines. `ada acp` starts an ACP session over stdio. Only protocol messages go to stdout in ACP mode.
- **Kernel.** [`Kernel.go`](src/Kernel.go) owns session activity, catalog and plugin state, live shells and MCP connections, and update subscribers. [`llm.go`](src/llm.go) streams model results through the [wire adapters](src/wire) for Anthropic Messages, OpenAI Responses, OpenAI Chat Completions and Gemini.
- **Execution planes.** [`Isolate.go`](src/plane/Isolate.go) starts a MoeJS runtime and an event loop. The [MCP client](src/plane/mcp.go) manages MCP connections and capability discovery in Go. [`sandbox.go`](src/sandbox.go) routes shell, hook and stdio MCP commands through the native sandbox helper when the scope requires it.

## One kernel behind every client

`make build` builds [`cmd/ada`](cmd/ada). The same executable handles scripts, line input and ACP clients.

The clients use [`Kernel.Start` and `Kernel.Prompt`](src/Turn.go) to run a turn. `Start` returns a result channel and lets the caller continue handling input or requests. `Prompt` waits for that result and for the session's outstanding background work, within the caller's context. Clients receive typed updates for model chunks, tools, approvals and sub-agent activity. The CLI formats text or JSON. ACP maps the updates to the negotiated protocol version.

The native turn loop owns the provider stream and the history. The [plugin registry](src/plugins.go) supplies hooks, prompts, commands, tools and agent profiles. The plugin bridge awaits results from an isolate through the Go event loop. This leaves the turn, model adapters and store available when the application runs with `--no-plugins`. See [Integrations](docs/integrations.md) for the supported APIs.

## Turns and scopes

```text
load history → compact if needed → stream model → finish
                     ↑                    │ tool calls
                     │                    ↓
                     └──── append results in call order
```

[`Turn.go`](src/Turn.go) runs each turn in a goroutine. It starts from the path selected by the session head, applies user and model hooks, streams an assistant response and dispatches the tools requested by the model. [`dispatch.go`](src/dispatch.go) tracks calls as waiting, running or complete.

- **Tool ordering.** Independent calls can run in parallel. A later call waits for an earlier conflicting write, a call on the same MCP server or a call on the same shell or agent handle. Hooks that can rewrite file inputs make the scheduler conservative about independence. Results can appear as they finish, and the store records them in request order. [`spill.go`](src/spill.go) saves large output and returns a preview.
- **Context.** [`context.go`](src/context.go) estimates the next request from actual provider usage and subsequent additions. The trigger uses the lower of `compact_threshold` and 85 percent of the model window after the output reserve. Compaction appends a summary, retains a recent suffix when space permits and carries the user's messages and file references forward. A provider context-overflow response triggers a condensed summary and retry.
- **Recovery.** When output hits the token limit, the loop can ask for a continuation with a higher output allowance. It reports incomplete tool calls as unexecuted so the model can issue smaller calls. It nudges an empty reply once, warns when an identical tool call fails twice and stops repeating it after four failures. A child can use a final tool-free step to write its report.

[`Scope.go`](src/Scope.go) carries the saved session, resolved workspace, configuration, allowed tools, permission ceiling, approval callback and update sink. The kernel passes a cancellation context into the turn, model request and tool dispatch. Each root session also has activity that tracks work such as background sub-agents and queued reports.

The active scope supplies the model, effort, write roots and network policy. The gate applies the stricter of the selected permission mode and the inherited ceiling. Approval waits are asynchronous with respect to other sessions. The CLI displays the diff and reads a decision from an attached terminal. Structured output never prompts. ACP uses `session/request_permission`. Cancellation withdraws the pending request.

## Sub-agents

The [`agent` tool](src/subagent.go) starts a child turn in its own session. The store links the child to the parent session and the event that spawned it. The parent receives a taint-framed report with the child's identity, stop reason and usage.

- **Profiles.** Built-in, user, project and plugin profiles can set tool access, permission ceilings, model, effort, step limits, context mode and worktree use. The agent's allowed tools are checked when composing the prompt and when dispatching a call. See [Agent profiles](docs/subagents.md#agent-profiles).
- **Context.** A fresh child starts from its task. A forked child starts from the parent's assistant event. Following event parents across sessions gives the child the existing history without duplicating the events. The fork starts with the parent's prompt and tool prefix so providers can reuse their prompt cache.
- **Foreground and background.** A foreground child returns its report as the `agent` tool result. A background call returns a handle and queues an `agent_report` when the child finishes. The parent receives that report at a step boundary, or the kernel starts a report turn if the parent is idle. A child can receive a follow-up or stop request addressed by its ID.
- **Isolation.** `isolation: "worktree"` gives the child a checkout under the data directory with its own write root. The report describes changes and the host can remove an unchanged worktree.
- **Limits and usage.** `subagent_max_parallel` limits active children across the kernel and queues the rest. `subagent_max_depth` limits nesting. Each child's scope intersects its parent's access, and its usage is charged to the parent. `budget_usd` applies to the root's whole turn tree.

## Scoped handles make plugins reversible

[`plugins.go`](src/plugins.go) owns the registrations for the current plugin set. A plugin has an isolate, a load handle and a configuration. Its tools, commands, hooks, prompts and profiles record the owning isolate. The registry removes those entries with their owner, and closing the isolate cancels its pending work. `/reload` closes the old set and loads the new one. Recorded sessions can include `plugin_load` and `plugin_reload` events.

The isolate event loop owns guest callbacks, timers and Promise settlement. A host operation can run in Go while the guest awaits it. Plugin tool and model calls can name an active `session_id`, in which case they use that session's scope and accounting. Otherwise they use the plugin set's base scope. `ada.agents.spawn` delegates through the same gate and agent scheduler.

Each plugin has a guest memory budget of 128 MiB by default (`plugin_mem_mb`). The isolate interrupts a guest slice that runs for 30 seconds. Host operations have their own context and deadlines. Closing the plugin stops guest work and cancels in-flight calls. Codemode uses a fresh budget of 64 MiB and a default wall-clock timeout of 60 seconds, including time spent awaiting tools. See [Plugins](docs/plugins.md) and [Codemode](docs/codemode.md).

For network access, [`ada.fetch`](src/plugin_fetch.go) checks the scope's network policy and the hosts granted in the user's plugin configuration. `ada.secret(name)` produces a placeholder that Go resolves while building a permitted request. Expansion must preserve the destination scheme and host. The fetch bridge redacts those values from response data before returning it to the isolate.

## Deferred discovery and Codemode keep turn 1 small

The [base tools](src/tools.go) cover the common read, edit and shell operations. Other built-ins, plugin tools and MCP tool schemas enter the visible catalog when the model needs them.

- **`tool_search`** matches the query against deferred built-ins, plugin registrations and the scope's MCP catalog. MCP discovery connects on demand, and its cached schemas carry expiry and cache-scope information. Activations are saved in the event tree so rewinding to an earlier head also restores the visible tool set. The Anthropic adapter can send activations as inline tool additions for models that support them.
- **`codemode`** runs a model-written async function body in a fresh [isolate](src/plane/codemode.go). The script can sequence several host tool calls within one model step. Each call receives the current scope's permissions, uses the same dispatch path as a direct tool call and records an `inner_tool_call`.

```text
model requests a call
  → optional Codemode isolate issues a host tool call
  → before_tool hooks inspect or rewrite the input
  → the capability gate applies grants, rules and approval
  → the tool, provider or child process runs
  → the kernel redacts and records the result
```

MCP over stdio runs through the supervised process path. HTTP MCP supports Streamable HTTP, OAuth, resources, prompts and task operations handled by the Go bridge. See [MCP](docs/mcp.md).

## Security lives below MoeJS and MCP

The security boundary is the Go capability gate together with OS enforcement for child processes. Guest code and tool results enter the kernel through restricted interfaces. [Security model](docs/security.md) and [Permissions](docs/permissions.md) describe the policy in use.

| Concern | Enforcement |
| --- | --- |
| Filesystem writes | File tools resolve paths and apply the scope's write policy. Shell commands, hooks and stdio MCP subprocesses use Landlock on Linux or Seatbelt on macOS when the OS sandbox is enabled or required by the scope. Approved additional `write_paths` apply to the individual shell command. |
| Network | The scope's network policy applies to web tools, plugins and sandboxed children. The web fetch path checks resolved addresses at redirect boundaries. Plugin fetch checks the user's host grant before resolving placeholders. |
| Credentials | The host resolves keychain or named environment credentials and scrubs secret-looking variables from child environments. Known values and token formats are redacted from tool results and portable checkpoints. [`secrets.go`](src/secrets.go) owns the host-side store and redaction. |
| Runaway JavaScript | MoeJS accounts for guest allocations. The event loop and host contexts enforce deadlines and cancellation. |
| Untrusted evidence | File, shell, MCP and agent results carry source information and are framed as untrusted data when rendered to the model. Checkpoint imports treat recorded file paths and contents as data. |
| Approvals | [`gate.go`](src/gate.go) applies scope limits, then the applicable [permission rules](src/rules.go). Deny rules take precedence in every mode. The default `auto` mode uses a [reviewer](src/reviewer.go) for risky calls and passes user messages and tool calls as evidence. The client handles approval when the mode or review outcome requires it. |
| Repository hooks | A hook from shared project config goes through shell approval. The user's own configuration owns plugin network and secret grants. |
| Sub-agents | Children inherit scope ceilings. Tool access, network and write roots can narrow within that boundary. The scheduler limits active children and depth. |

Plugins run in the Ada process. Use the [platform restrictions](docs/platforms.md#limitations) when choosing a sandbox policy. A required sandbox rejects unsupported child execution on Windows.

## An event-sourced tree for branching, checkpoints and replay

[`Store.go`](src/Store.go) keeps the conversation in SQLite. Each event identifies its session and its parent. Appending an event advances the session head in the same transaction. Separate sessions can share a history prefix through their event links.

```sql
CREATE TABLE events (
    id TEXT PRIMARY KEY,
    parent_id TEXT NOT NULL,
    session_id TEXT NOT NULL REFERENCES sessions(id),
    ts_ns INTEGER NOT NULL,
    kind TEXT NOT NULL,
    tokens_in INTEGER NOT NULL DEFAULT 0,
    tokens_out INTEGER NOT NULL DEFAULT 0,
    tainted INTEGER NOT NULL DEFAULT 0,
    payload TEXT NOT NULL,
    plugin_id TEXT NOT NULL DEFAULT ''
);
CREATE INDEX events_session ON events(session_id, ts_ns);
```

The `sessions` table stores heads, workspaces, titles and sub-agent ancestry. `blobs` stores file snapshots by content hash and `mcp_catalog` stores scoped tool schemas. Existing databases receive required columns during open.

The user event carries the message, the command when applicable and attached content blocks. Context events carry additions from hooks or MCP prompts. Assistant, tool, activation, compaction and agent report events add to the path. Each model request reconstructs the visible conversation from the selected head.

- **Branch and rewind.** [`rewind.go`](src/rewind.go) moves the head, undoes tracked file edits on the abandoned path and can redo edits on the destination path. It checks the restore roots and detects conflicts with intervening edits. The following append starts the next branch. Compaction adds an event to the current path.
- **Sub-agent sessions.** A forked child's path crosses the parent's event history. Rewinding a parent to a point before the spawn leaves the child attached to the original branch.
- **Checkpoints.** [`checkpoint.go`](src/checkpoint.go) writes a version 3 JSON document with the session tree, descendant sessions and the file snapshots it can carry. Exports redact credentials, and imports retain the session IDs. See [Checkpoints](docs/rewind.md#checkpoints).
- **Replay.** [`replay.go`](src/replay.go) feeds a recorded branch to the selected plugin variants. Recorded provider turns and tool results replace live calls. The report includes context sizes, policy decisions, compactions and the first differing model call. With `--deep`, replay also uses the recordings from child sessions.

## Status and open work

The [model catalog](src/catalog.go) layers the built-in snapshot, the downloaded registry and local provider settings. Account model lists load from separate caches. The streaming adapters support the modalities described by each model and use the provider's prompt cache fields where available. [Providers](docs/providers.md) covers model selection and subscription sign-in.

[Commands](src/commands.go) and [skills](src/skills.go) supply prompt text and command expansion. [Hooks](docs/hooks.md) and plugins can extend the turn at explicit lifecycle points. The kernel normalizes prompts, mentions and attachments from its clients into shared content blocks.

The [release workflow](.github/workflows/release.yml) builds and smoke-tests the five CLI targets and runs the Go and Linux end-to-end suites. [Development](docs/development.md#testing) describes the scripted provider and MCP fixtures. The Windows OS sandbox and out-of-process plugin isolation are open work. See [Platforms and limitations](docs/platforms.md) for the supported configurations and test coverage.

## Sources

- [Oi v0.1.22 design](https://github.com/egoist/oi/blob/v0.1.22/DESIGN.md) describes the reference architecture and its historical harness comparisons.
- [MoeJS](https://github.com/MoeForge/moejs) and the [Go dependency manifest](go.mod) identify the JavaScript runtime and supporting libraries.
- [Integrations](docs/integrations.md), [Security model](docs/security.md), [Sub-agents](docs/subagents.md), [Plugins](docs/plugins.md) and [Development](docs/development.md) describe the supported interfaces and operational limits.
