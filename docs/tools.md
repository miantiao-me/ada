# Tools

Type `/tools` during a conversation to see which tools are available. Your [profile](tasks.md#profiles-and-workspaces) and [plugin settings](plugins.md#official-plugins) determine the list. Ada can discover more tools as it needs them or [combine calls with Codemode](codemode.md).

| Tool | What it does |
| --- | --- |
| `ask_user` | Ask one or more [questions](tasks.md#questions-and-waits) with choices or free text. |
| `wait_for` | Pause a saved task for a reply or a specified time. |
| `agent_message` | Send progress or a question from a sub-agent to its parent. |
| `read` | read a text file, a directory listing, or an image |
| `write`, `edit` | create or overwrite a file; replace an exact string. Both can be [rewound](rewind.md) |
| `bash` | run a command (in the sandbox when it's on; `write_paths` names other directories it writes to); `run_in_background` for dev servers and watchers |
| `bash_output`, `bash_kill` | read a background shell's output; stop it |
| `grep` | regex search over file contents, respecting `.gitignore` |
| `glob` | find files by glob, newest first, respecting `.gitignore` |
| `web_fetch` | fetch a URL as Markdown, text or an image |
| `web_search` | search the web |
| `history_search` | find earlier messages on this session branch |
| `list_mcp_resources`, `read_mcp_resource` | list or read resources from configured [MCP servers](mcp.md) |
| `agent` | start a [sub-agent](subagents.md) |
| `tool_search`, `codemode` | find more tools; run a script that chains tool calls (see [Codemode](codemode.md)) |

`grep` and `glob` are built in, so they work the same everywhere without `rg`. They skip `.git` and credential stores.

Independent calls in one model step can run in parallel. Ada orders conflicting file operations, calls to the same MCP server and operations on the same background handle. A `read` after an `edit` sees the change. A workspace-wide search waits for earlier file writes.

## Long output

In a saved session, Ada writes direct tool results longer than about 30 KB to `<data dir>/tool-output/<session>/` when possible. The model sees the beginning and end of the result and the path to the saved file. It can page through the rest with `read` (offset and limit) or search it with `grep`. Shell output keeps more of its end, where errors and the exit code are. Saved outputs are removed once their session has been idle for 14 days.

With `--no-save` and for nested calls, Ada shortens long text without writing a separate file. [Codemode](codemode.md) receives structured MCP data before the audit preview is shortened.

`read` itself stops at about 30 KB of whole lines and says which `offset` to continue from.

## Context

As a conversation fills the model's context window, Ada summarizes older messages and keeps recent turns and tool results. Use `/compact` to summarize early, or give it a focus such as `/compact retain decisions and unresolved issues`. Ask Ada to search earlier messages if a detail is missing.

You can lower `compact_threshold` in [configuration](configuration.md) to summarize sooner. Ada may summarize earlier for a model with a smaller context window.

## When a task stops

- **The reply was cut short.** Ada tries to continue. Incomplete tool calls are discarded. Try splitting a long request into smaller tasks if the reply keeps reaching its limit.
- **A tool keeps failing.** Check the last error, the file path and the tool's permissions. Correct the problem and continue with `ada -c`.
- **The provider is busy.** Ada retries temporary failures. Check your [plan limits](providers.md#subscriptions) or [switch models](providers.md#switching-models) if retries fail.

## Web

`web_fetch` and `web_search` are off with `network: false` or `--no-net`. `web_fetch` refuses local and private addresses unless a `web_fetch(domain:...)` rule allows the host. Behind a fake-IP / TUN proxy (Mihomo, Clash, Surge, Tailscale), set `"web_fetch": { "allow_private_dns": true }` in `~/.config/ada/config.json` (or `~/.config/ada/projects.json`) to allow DNS-resolved private IPs while still blocking literal local, private, and cloud-metadata hosts/IPs.

`web_search` uses the `web_search` backend from config, otherwise the first of `BRAVE_API_KEY`, `TAVILY_API_KEY` or `EXA_API_KEY` that is set, otherwise DuckDuckGo.
