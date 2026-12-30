# Tools

Enter `/tools` to check what your [profile](tasks.md#profiles-and-workspaces) and [plugins](plugins.md#official-plugins) allow.

| Tool | Use |
| --- | --- |
| `read` | Open text, images or directory listings. |
| `grep`, `glob` | Search content by regex or list matching paths newest first. Both respect `.gitignore` and skip `.git` and credential stores. |
| `write`, `edit` | Create or replace a file, or replace exact text. Both support [rewind](rewind.md). |
| `bash` | Run a command. Use `write_paths` for extra directories and `run_in_background` for temporary jobs. |
| `bash_output`, `bash_kill` | Read or stop a background process. |
| `web_fetch`, `web_search` | Fetch Markdown, text or images, or search the web. |
| `history_search` | Find earlier messages on the active branch. |
| `ask_user`, `wait_for` | Ask [questions](tasks.md#questions-and-waits) or pause for a reply or timer. |
| `agent`, `agent_message` | Start a [sub-agent](subagents.md) or send an update to its parent. |
| `list_mcp_resources`, `read_mcp_resource` | Browse [MCP resources](mcp.md). |
| `tool_search`, `codemode` | Discover tools or [combine calls](codemode.md). |

Independent calls can run in parallel. Ada orders conflicting file operations, calls to the same MCP server and operations on one background handle. A read or search after a write sees the change.

## Background commands

A foreground `bash` command has two minutes by default. Background commands run until they finish, you stop them or Ada exits. Set `timeout_ms` on either kind of command to limit it to 1–1800 seconds.

In a one-shot run such as `ada -p`, Ada exits after the reply. Use a service manager for a server that must stay up afterwards. Check readiness by sending a real request from a separate client.

## Long output

Ada previews up to about 8 KiB of text per tool. Calls in one model response share 16 KiB, so four parallel calls get about 4 KiB each. Smaller model windows reduce both limits. Use the next `offset` from `read` or `start` from `web_fetch` to continue. Long lines may be clipped.

For other long results, the preview includes the beginning and end. Shell previews favor the last lines and exit status. When possible, saved sessions keep the redacted output in `<data dir>/tool-output/<session>/` for 14 idle days. Use `read` or `grep` on the path in the preview. Large batches list the directory once and give a filename for each saved result. With `--no-save`, no output file is created.

To read a long background agent report, pass the event ID from its preview to `history_search`. Use each `next_offset` as the next `offset` until the response omits it.

[Codemode](codemode.md) can filter larger results before returning a preview. Its nested calls use separate limits and receive structured MCP data intact.

## Context

Repeated reads of the same page can refer back to an identical result. Ada keeps recent results in detail. When `history_search` is available, older long results can show just the beginning, end and an event ID. Ask Ada to look up the original by ID for exact wording.

Enter `/compact retain decisions and open issues` to guide a summary, or lower [`compact_threshold`](configuration.md). Smaller context windows can trigger earlier summaries. After compaction, Ada can use `tool_search` to rediscover tools it no longer needs in the current context.

## When a task stops

- When a tool times out, Ada reports the error to the model so it can continue. A [task deadline](tasks.md#limits-and-structured-results) stops the whole task. Check for changes before repeating a timed-out action.
- If a reply keeps getting cut short, split the task. Ada tries to continue and discards incomplete calls.
- For repeated tool errors, check the path and permissions, then run `ada -c`.
- If provider retries fail, check [plan limits](providers.md#subscriptions) or [switch models](providers.md#switching-models).

## Web

`--no-net` or `"network": false` disables both web tools. `web_fetch` blocks private and local addresses unless a `web_fetch(domain:...)` rule allows the host. For a fake-IP proxy, set `"web_fetch": { "allow_private_dns": true }` in personal settings. Literal private IPs, local hosts and cloud metadata remain blocked.

`web_fetch` normally returns the whole page as Markdown. For news and blog posts, ask Ada to use `article: true` to focus on the main text. Complex or incomplete pages fall back to the full page. `raw: true` takes precedence and returns the HTML source. Keep the same options when continuing with `start`.

`web_search` uses your configured backend, then checks `BRAVE_API_KEY`, `TAVILY_API_KEY` and `EXA_API_KEY` in order. The fallback is DuckDuckGo.
