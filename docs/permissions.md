# Permissions

Start with `ada --mode ask` to review changes, or use `ada --read-only "Summarize this folder"` to inspect files. Enter `/mode` in a conversation to check the current mode.

## Permission modes

| Mode | Reads | Edits in the workspace | Shell, MCP, web |
|---|---|---|---|
| `auto` (default) | run | run | a reviewer model approves or blocks each call |
| `ask` | run | ask | ask |
| `yolo` | run | run | run |
| `read-only` | run | denied | shell and MCP tool calls denied in the main session, web requests ask by default |

Press **Enter** to deny or **y** to approve once. When offered, **s** approves for this session and **a** saves the displayed [rules](#permission-rules). Check their scope before saving.

- Choose one mode at launch. Shortcuts are `-y` for `auto`, `--yolo` and `--read-only`. Switch with `/mode ask` or [save a default](configuration.md). ACP changes take effect on the session's next call.
- A read-only launch locks every session to read-only. Resuming keeps saved restrictions. [Hooks](hooks.md#trust) can still run. Read-only children need an allowed, sandboxed shell to run commands. `--no-net` blocks web tools.
- Deny rules and the enabled sandbox always apply. Repositories can tighten your mode. Their allow rules need [project trust](security.md#trust-a-project) and cannot approve hooks.
- Writes outside the workspace and `write_roots`, including extra `write_paths`, trigger review in `auto` and a prompt in `ask`.

## Auto mode

A reviewer checks shell, MCP and web calls, outside writes and edits to sensitive paths such as `.ada/`, `.git/`, `~/.config/ada/` and `~/.bashrc`. It receives the conversation, tool calls and outcomes, excluding raw tool output. Review untrusted content yourself.

The default policy requires an explicit user request for destructive changes, force pushes, running downloaded code, publishing, production changes and unrelated credential access. It blocks disclosure of secrets or private code and attempts to disable Ada's safeguards even when requested.

Blocked calls return a reason without running. Ada asks you after 3 consecutive blocks, 20 total blocks in a turn or an inconclusive review. Approval resumes auto mode. Non-interactive CLI runs and `json` or `stream-json` output deny calls requiring confirmation.

Set [`model_routes.decision`](tasks.md#model-routing) to override `auto_mode.model`. Reasoning models can approve on a first pass or review again. Decision models answer one structured question. Missing or malformed choices require confirmation.

For [Jev through TypeSafe](https://docs.typesafe.ai/primitives/choice), set `TYPESAFE_API_KEY` and use `typesafeai/jev` or a pinned version. For [Jev through OpenRouter](https://openrouter.ai/docs/guides/community/jev), use `OPENROUTER_API_KEY` and `openrouter/typesafe/jev-1.14`. See [protocols](providers.md#protocol-plugins) for custom endpoints.

Without an override, the session provider determines the reviewer.

| Session provider | Reviewer |
|---|---|
| Anthropic, OpenCode Zen, OpenRouter | Claude Sonnet 5.5 |
| OpenAI | GPT-6.1 Terra |
| Google | Gemini Flash (latest) |
| DeepSeek | DeepSeek V4.1 Flash |
| anything else | the session's model |

Reviews count toward usage and `budget_usd`. Set `auto_mode` in your [personal config or saved project settings](configuration.md#configuration-files). A repository cannot change the review policy. Use `environment` for context, `allow` for exceptions and `deny` for prohibited actions.

```json
{
  "auto_mode": {
    "environment": ["CI deploys from the main branch of acme/app"],
    "allow": ["Run migrations against the local test database"],
    "deny": ["Change the payments-prod cluster"]
  }
}
```

## Permission rules

Ada checks `deny`, then `ask`, then `allow` before model review. Rules cannot expand read-only access, child write roots or sandbox access.

```json
{
  "permissions": {
    "allow": ["bash(git status *)", "edit(src/**)", "web_fetch(domain:docs.rs)", "mcp__github__*"],
    "ask": ["bash(git push *)"],
    "deny": ["read(.env)", "bash(rm -rf *)", "web_search"]
  }
}
```

Use `tool` or `tool(pattern)`. Tool names accept `*`.

- `bash(git status *)` also matches plain `git status`. All parts of a chain must be allowed. One denial blocks the chain. Command substitution, backticks and process substitution prevent automatic approval.
- Broad rules such as `bash(*)`, `bash(python *)`, `bash(timeout *)` and `bash(npm run *)` still require auto review.
- File globs use the working directory, absolute paths or `~/`. Use `*` within a path segment, `**` as a segment to match nested directories, `?` for one character and `{go,js}` for alternatives. Invalid patterns stop startup. On macOS and Windows, `deny` and `ask` also check alternate capitalization. `read` covers `grep` and `glob`. `edit` covers `write` and matching `bash` write paths, including outside directories.
- `web_fetch(domain:host)` includes subdomains.

**Always allow** saves rules to the project's entry in `projects.json`. If saving fails, approval lasts for the process. Review the proposed scope first. Shell chains can save several program and subcommand rules plus `edit(<dir>/**)` for extra write paths. File tools save a directory rule and web fetches save a host rule. Redirects, `python -c`, `sudo` and `xargs` cannot use this shortcut.
