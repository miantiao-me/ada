# Codemode

Ask Ada to combine tool calls and return just the results you need.

```sh
ada --profile research -p "Use Codemode to count Markdown files and list the first five paths."
```

A script can discover [plugin tools](plugins.md) or [MCP tools](mcp.md#calling-tools), inspect their inputs and call them in one model step. For example, it can group issues by owner and send only the counts to the model. A direct `tool_search` makes matching tools available on the next request.

## Expose only Codemode

To route all calls through scripts, add this to [configuration](configuration.md).

```json
{ "plugins": { "builtin.codemode": { "options": { "only": true } } } }
```

Use `coding`, `research` or another profile with `codemode`. Profiles without it lose all tools. Scripts cannot call `ask_user`, `wait_for` or `agent_message`, so these tools are unavailable in this mode.

## Limits and visibility

- Each script runs in a fresh [MoeJS environment](plugins.md#user-plugins). Use tools for file and network access. Permissions, hooks and logging apply to nested calls.
- The script, discovery requests and nested calls each count toward `max_tools`. Defaults are 64 MB and 120 seconds including tool waits. Adjust `codemode_mem_mb` and `codemode_timeout_ms` if needed.
- The model receives the return value, console output and errors. Your editor and session history can still show intermediate calls.
