# Architecture

```text
clients      CLI (single prompt or line input) · ACP v1/v2 over stdio (ada acp)
                                      │ all drive one Kernel
kernel       SQLite event tree · permission gate · HTTP model adapters
(Go)         Turns in Scopes (root agents and sub-agents) · MCP client
                  │ host functions                        │ re-exec ada __sandbox
planes       MoeJS isolates                           OS sandbox (Landlock / Seatbelt)
             plugins (one runtime per plugin)         shell commands, hooks, stdio MCP servers
             Codemode (one runtime per call)           write roots, network on/off
```

- **Turns.** `Turn.go` runs cancellable turns concurrently across sessions and sub-agents. Independent tool calls within a step run in parallel. A call that touches a file waits for earlier writes to it. Results return to the model in request order. Before each model request, the turn estimates the input size and compacts older context when it reaches the threshold.
- **Scopes.** `Scope.go` carries a session's working directory, model, effort, permissions and approval callback through model and tool calls. The kernel publishes typed updates to the CLI and ACP clients.
- **Tools.** The model starts with the core tools, `agent`, `tool_search` and `codemode`, subject to the scope's permissions. `tool_search` can activate deferred built-ins, plugin tools and MCP tools. Rewind can undo a tool activation.
- **Event log.** SQLite appends messages, tool results, activations, plugin loads, sub-agent spawns and compactions to a per-session tree. Resume follows the current branch, and compaction appends a summary. A rewind moves the head and can restore a recorded file snapshot. Checkpoints carry the session tree and its file changes.
- **Prompt caching.** The system prompt uses the session's start date and tools are ordered consistently. Sub-agents that fork the conversation reuse the parent's system prompt. `make e2e` checks that successive requests reuse the cached prefix and that compaction requests use the same prefix as the turn.
- **JavaScript.** Host calls return promises and run in Go goroutines. Each MoeJS isolate has an event loop that settles its promises. Runtimes have memory limits and can be interrupted. Codemode defaults to 64 MB and 60 seconds.
- **Providers.** The adapters under `src/wire` translate shared content blocks to Anthropic Messages, OpenAI Responses, Chat Completions and Gemini. SSE decoders stream partial output and gather tool calls for the next step. Opaque reasoning is replayed only to the model that produced it.
- **Permissions.** The Go gate applies rules and routes approvals for clients. Linux Landlock and macOS Seatbelt constrain shell and stdio MCP subprocesses when enabled.
