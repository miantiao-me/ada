# Security model

Enforcement lives in the ada kernel and the OS sandbox, never in plugins.

| Threat | Protection |
| --- | --- |
| Writing outside the workspace | `write` and `edit` check paths against the workspace and `write_roots`, with symlinks resolved; a write anywhere else goes to the reviewer (`auto`) or asks you (`ask`). With `sandbox: on`, shell commands, hooks and MCP servers run under Landlock (Linux) or Seatbelt (macOS) and can only write to the workspace, `write_roots`, `$TMPDIR` and the `write_paths` an approved `bash` call lists. Read-only and worktree sub-agents, and `--no-net`, use the sandbox even when it's off. |
| Reading credentials | `~/.ssh`, `~/.aws` and other credential stores are unreadable. |
| Leaking secrets | Keys come only from the OS keychain or named env vars. Subscription and MCP OAuth tokens stay in the keychain too. Where there is no OS keychain, they go to a file only your user can read (`~/.local/share/ada/secrets.json`), which the file tools may not open. Plugins never see their credentials: `ada.fetch` fills them in as it sends a request to a host you granted. Secret-looking env vars are removed from child processes. Known secrets and token formats (`sk-ant-…`, `ghp_…`, `AKIA…`, …) are redacted from tool output before the model or the logs see it. |
| Network access | `--no-net` blocks network for shell commands, MCP servers, web tools and plugins. `web_fetch` refuses local and private addresses unless a rule allows the host; your own config can set `web_fetch.allow_private_dns` for fake-IP / TUN proxies while still refusing literal local, private and cloud-metadata addresses (checked at every redirect hop). A plugin's `ada.fetch` reaches only the hosts your own config grants it. |
| Prompt injection | Tool output reaches the model wrapped in `<untrusted-data>` frames it can't close early, and the system prompt treats it as data, not instructions. |
| Unapproved actions | In the default `auto` mode, a reviewer model checks shell, MCP and web calls, writes outside the workspace and edits to protected files before they run, without seeing tool output; see [Auto mode](permissions.md#auto-mode). In `ask` mode, reads run automatically; writes, shell, MCP and web calls ask first, showing the diff for file changes. Deny rules hold in every mode, `yolo` included. |
| Repository config | Hooks from a repository's `.ada/config.json` need your approval, and it can't grant plugins network access or credentials, or enable `web_fetch.allow_private_dns`. Custom commands and skills are only prompt text. |
| Runaway scripts | Plugins and Codemode run with memory caps and deadlines, and can be cancelled. |
| Sub-agents | A sub-agent's permissions only narrow, and go through the same checks and sandbox. |
