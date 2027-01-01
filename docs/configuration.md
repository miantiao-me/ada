# Configuration

Enter `/status` to check the current model and permissions. To review changes in future sessions, enter `/mode ask --global` or `/mode ask --project` for this folder only.

| Scope | Example | Stored in |
| --- | --- | --- |
| This invocation | `ada -m provider/model "Summarize this"` | No change to defaults |
| Current conversation | `/model provider/model` | Session history after a turn |
| New sessions in this project | `/model provider/model --project` | Your entry in `projects.json` |
| Personal default | `/model provider/model --global` | Your `config.json` |

`/effort low`, `/fast on` and `/mode ask` accept the same scope flags. Explicitly saved defaults persist even with `--no-save`. These commands leave the repository's `.ada/config.json` untouched.

## Configuration files

For example, to ask before editing, put this in `~/.config/ada/config.json`.

```json
{ "permission_mode": "ask" }
```

Ada reads UTF-8 JSON with unique keys in this order. If set, `XDG_CONFIG_HOME` replaces `~/.config`.

1. `~/.config/ada/config.json` sets personal defaults.
2. `.ada/config.json` supplies repository settings.
3. `~/.config/ada/projects.json` holds your overrides and saved approvals by project path.

Later values usually win. Flags and `ADA_MODEL` override saved settings. Each `web_search` object replaces the previous one. Permission rules and hooks accumulate.

- Set `write_roots`, `auto_mode`, `max_retries` and `web_fetch` in your personal config or your project's entry in `projects.json`. Ada ignores these keys in the repository's `.ada/config.json`.
- The repository can tighten your permission mode. Its allow rules require [project trust](security.md#trust-a-project).

## Defaults

| Key | Purpose | Default |
| --- | --- | --- |
| `model` | [Provider and model ID](providers.md) | `deepseek/deepseek-flash` |
| `effort` | `none`, `minimal`, `low`, `medium`, `high`, `xhigh` or `max` | `high` |
| `fast` | [Fast tier](providers.md#fast-mode) if available | `false` |
| `providers` | [Endpoints and credentials](providers.md#custom-providers) | |
| `prompt_cache` | `5m`, `1h` or `off` | `5m` |
| `max_tokens` | Output tokens per request. `0` uses the model limit or 64,000 if unavailable | Model limit |
| `max_retries` | [Retries per model](tasks.md#model-routing), 0–7 | `7` |
| `max_steps` | Steps per turn | `200` |
| `compact_threshold` | Input tokens before [compaction](tools.md#context) | `400000` |
| `budget_usd` | Estimated cost limit per turn | None |
| `titles` | Generate session titles. Accepts a boolean or model ID | `true` |
| `auto_update` | Update standalone installs daily | `true` |

## Access and tools

| Key | Purpose | Default |
| --- | --- | --- |
| `permission_mode` | [Modes](permissions.md#permission-modes) include `auto`, `ask`, `yolo` and `read-only` | `auto` |
| `auto_mode` | Personal [review policy](permissions.md#auto-mode) | |
| `permissions` | [Allow, ask and deny rules](permissions.md#permission-rules) | |
| `sandbox` | [OS isolation](security.md) with `off`, `on` or `require` | `off` |
| `network` | Network access for tools, MCP and plugins | `true` |
| `write_roots` | Additional writable directories | |
| `bash_timeout_ms` | Default timeout for foreground shell commands | `120000` |
| `mcp_discovery_timeout_ms` | Time to discover tools per [MCP server](mcp.md#calling-tools) | `10000` |
| `mcp_tool_timeout_ms` | Time per MCP tool call | `120000` |
| `host_tool_timeout_ms` | Time per tool call handled by an [ACP client](integrations.md#acp) | `120000` |
| `codemode_mem_mb`, `codemode_timeout_ms` | [Codemode](codemode.md) memory and time limits | `64`, `120000` |
| `plugin_mem_mb` | Memory per plugin | `128` |
| `plugins` | [Options, hosts and credentials](plugins.md#settings) | |
| `subagents` | `true`, `false` or `"explicit"` for requested delegation only | `true` |
| `subagent_max_parallel`, `subagent_max_depth` | [Concurrency and nesting](subagents.md#limits) | `6`, `1` |
| `hooks` | [Commands triggered by events](hooks.md) | |
| `skills` | [Shared roots, exclusions and extra directories](prompts.md#skills) | `shared_roots: true` |
| `web_fetch` | [Private DNS for proxies](tools.md#web) | `allow_private_dns: false` |
| `web_search` | `provider` (`brave`, `tavily`, `exa`, `searxng` or `duckduckgo`), `url` and `api_key` | Automatic |

## Task settings

Set [`task`, `model_routes`, `workspaces` and `cache_reads`](tasks.md) in your personal config or a project's entry in `projects.json`. Repository settings cannot enable them. Check [hook permissions](hooks.md#trust) separately.

`ada -s SESSION_ID` and `/resume SESSION_ID` open the saved workspace with its project settings and trust rules. Check `/status` for the active directory. Relative paths in `--prompt-file`, `--file`, `--image`, `@` mentions and file tools start there. Relative `--db` and `--plugin` paths stay anchored to the directory where you started Ada.

Ada stores conversations in `~/.local/share/ada/ada.db` or `$XDG_DATA_HOME/ada/ada.db`. Use `--db PATH` or `ADA_DB` to select a separate database.

Use `ada -c` to continue the last active conversation here. `ada sessions` and `ada log` use the same directory and skip empty sessions. Add `--all` to either command to include other directories.

### Clean up conversations

Preview old conversations before deleting them. Choose one positive limit. Add `--all` to apply the limit across workspaces in this database, or `--json` to list the selected IDs and counts.

```sh
ada clean --days 7
ada clean --days 30 --delete
ada clean --keep 100 --all
```

`--days N` selects conversations inactive for more than N days. `--keep N` keeps the most recent N saved conversations. Activity on any branch or child counts toward the parent conversation. Ada also keeps open, waiting and interrupted sessions and any history that a retained conversation depends on.

Only `--delete` removes the selected history, child sessions, local usage records and unshared undo snapshots. Workspace files stay in place. [Export a checkpoint](rewind.md) first if you might need to restore a conversation.
