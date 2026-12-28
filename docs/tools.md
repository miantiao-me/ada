# Tools

Enter `/tools` to check what your [profile](tasks.md#profiles-and-workspaces) and [plugins](plugins.md#official-plugins) allow.

| Tool | Use |
| --- | --- |
| `read` | Open text, images or directory listings. |
| `grep`, `glob` | Search content by regex or list matching paths newest first. Both respect `.gitignore` and skip `.git` and credential stores. |
| `write`, `edit` | Create or replace a file, or replace exact text. Both support [rewind](rewind.md). |
| `bash` | Run a command. Use `write_paths` for extra directories and `run_in_background` for servers. |
| `bash_output`, `bash_kill` | Read or stop a background process. |
| `web_fetch`, `web_search` | Fetch Markdown, text or images, or search the web. |
| `history_search` | Find earlier messages on the active branch. |
| `ask_user`, `wait_for` | Ask [questions](tasks.md#questions-and-waits) or pause for a reply or timer. |
| `agent`, `agent_message` | Start a [sub-agent](subagents.md) or send an update to its parent. |
| `list_mcp_resources`, `read_mcp_resource` | Browse [MCP resources](mcp.md). |
| `tool_search`, `codemode` | Discover tools or [combine calls](codemode.md). |

Independent calls can run in parallel. Ada orders conflicting file operations, calls to the same MCP server and operations on one background handle. A read or search after a write sees the change.

## Long output

For direct results over about 30 KB, saved sessions keep the full output in `<data dir>/tool-output/<session>/` when possible. The model sees the start, end and path. Shell previews favor the end. Files expire after 14 idle days.

Use `grep` or page through the file with `read`. Each read returns about 30 KB of whole lines and a continuation `offset`. Nested calls and `--no-save` shorten long text without saving a separate file. Codemode gets structured MCP data before preview truncation.

## Context

Ada summarizes older messages and keeps recent turns and tool results. Enter `/compact retain decisions and open issues` to guide a summary, or lower [`compact_threshold`](configuration.md). Smaller context windows can trigger earlier summaries. Ask Ada to find exact wording with `history_search`.

## When a task stops

- If a reply keeps getting cut short, split the task. Ada tries to continue and discards incomplete calls.
- For repeated tool errors, check the path and permissions, then run `ada -c`.
- If provider retries fail, check [plan limits](providers.md#subscriptions) or [switch models](providers.md#switching-models).

## Web

`--no-net` or `"network": false` disables both web tools. `web_fetch` blocks private and local addresses unless a `web_fetch(domain:...)` rule allows the host. For a fake-IP proxy, set `"web_fetch": { "allow_private_dns": true }` in personal settings. Literal private IPs, local hosts and cloud metadata remain blocked.

`web_search` uses your configured backend, then checks `BRAVE_API_KEY`, `TAVILY_API_KEY` and `EXA_API_KEY` in order. The fallback is DuckDuckGo.
