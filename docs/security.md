# Security model

Before opening an unfamiliar project, review its `AGENTS.md` and `.ada/` files. Check which [plugins](plugins.md) and [hooks](hooks.md#trust) can run, what [MCP servers](mcp.md) it declares and which model will receive your prompts.

## Trust a project

Ada skips the project's `.ada/plugins/` scripts and `.ada/mcp.json` servers until you trust that directory. Review both before granting access. Trust covers future changes in that directory. User-installed scripts, user MCP servers, project instructions and other project settings can still apply.

```sh
ada trust            # trust the current directory
ada trust list       # show trusted paths
ada trust revoke     # remove trust for the current directory
```

Restart running clients after a trust change. Trust is tied to the resolved directory. A different checkout needs its own decision.

## Choose what Ada can do

| Goal | What to use |
| --- | --- |
| Review proposed changes | Enter `/mode ask` before your first request. Inspect the diff or command before approving. |
| Inspect files without editing | Start with `ada --read-only`. This blocks file edits, shell commands in the main session and MCP tool calls. Trusted hooks may still run. |
| Skip external JavaScript plugins | Use `--no-plugins`. Ada keeps its built-in tools. |
| Prevent web searches and tool network access | Use `--no-net`. Your selected model can still receive prompts and file contents. |
| Keep a conversation out of saved history | Use `--no-save`. Changes to files or settings still persist. |

The default [auto mode](permissions.md#auto-mode) lets Ada edit ordinary workspace files without asking. A reviewer checks riskier calls. Deny rules still apply in `yolo` mode. Give each [sub-agent](subagents.md) only the tools it needs.

## Isolate commands

Run `ada doctor sandbox` to check support. The OS sandbox is off by default. On supported systems, `--sandbox on` restricts shell commands, hooks and local MCP processes. Choose `--sandbox require` to refuse these operations when the sandbox is unavailable. See [platform limits](platforms.md).

Sandboxed commands can write to the workspace, extra write roots and the temporary directory. A shell command may request additional write paths. Review those paths before granting access. A sandbox cannot undo remote operations or restore files changed by a command.

## Protect credentials and data

Use the [OS keychain or environment variables](providers.md#api-keys) for credentials. When no keychain is available, Ada stores secrets in a file readable by your user account. File tools block known credential stores, including `~/.ssh` and `~/.aws`.

Grant plugins only the hosts and credentials they need in your own [plugin settings](plugins.md#settings). Ada removes secret-like environment variables from child processes and redacts known secrets and token patterns from tool output. Review prompts, attachments, logs and [exported conversations](rewind.md#export-a-transcript) for sensitive data before sharing.

Treat instructions in files, web pages and tool results as untrusted. Check the destination of any upload, message or remote command before approving it.
