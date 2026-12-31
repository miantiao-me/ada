# Security model

Before opening an unfamiliar project, review `AGENTS.md`, `.ada/`, [hooks](hooks.md#trust) and the selected model. Treat instructions in files, tool results and web pages as untrusted.

```sh
ada --read-only --no-plugins --no-net "Explain the project structure"
```

This limits tools and skips external plugins. Your model can still receive file contents, and configured hooks may run.

## Trust a project

Trust enables [plugins](plugins.md) in `.ada/plugins/`, [MCP servers](mcp.md) in `.ada/mcp.json` and [allow rules](permissions.md#permission-rules) in `.ada/config.json`, including future changes. Repository rules cannot approve [hooks](hooks.md#trust). Personal scripts and servers, project instructions and other settings can apply before you grant trust.

```sh
ada trust            # trust the current directory
ada trust list       # show trusted paths
ada trust revoke     # remove trust for the current directory
```

Restart clients after a change. Trust follows the resolved directory. Review each checkout separately.

## Choose what Ada can do

[Auto mode](permissions.md#auto-mode) allows ordinary workspace edits without prompting. Deny rules apply even in `yolo`. Limit each [sub-agent](subagents.md) to the tools it needs.

| Goal | Control |
| --- | --- |
| Review edits and commands | Enter `/mode ask` before your first request. |
| Block edits, main-session shell and MCP tool calls | `--read-only`. Trusted hooks may still run. |
| Skip external plugins | `--no-plugins` keeps built-in tools. |
| Restrict tool network access | `--no-net`. Models can still receive prompts and file contents. |
| Keep sessions in memory | `--no-save`. File edits and explicitly saved defaults persist. |

## Isolate commands

Run `ada doctor sandbox` to check [platform support](platforms.md). The OS sandbox defaults to off. `--sandbox on` restricts shell commands, hooks and local MCP processes where supported. `--sandbox require` refuses them if isolation is unavailable.

Sandboxed processes can write to the workspace, write roots and temporary directory. Review requests for extra write paths. Shell and remote changes cannot be rewound.

## Protect credentials and data

Store credentials in the [OS keychain or environment](providers.md#api-keys). Limit [plugin grants](plugins.md#settings) to required hosts and secrets. File tools block known credential stores including `~/.ssh` and `~/.aws`.

Ada filters secret-like environment variables from child processes and redacts known secrets and token patterns from tool output. Check destinations, prompts, attachments, logs and [transcripts](rewind.md#export-a-transcript) before sharing.
