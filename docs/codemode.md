# Codemode

Use Codemode when a task needs several tool calls but you only want a short answer. Ada can find tools, inspect their inputs, combine calls and filter results in one model step. You can ask for that in plain language.

```sh
ada --profile research -p "Use Codemode to find Markdown files in this folder. Return the count and the first five names."
```

The same approach works with [MCP servers](mcp.md#calling-tools) and [plugin tools](plugins.md). For example, ask Ada to group open issues by owner and return counts. The script can work with the full structured result without sending every issue back to the model.

## Expose only Codemode

By default, the model can mix direct calls with scripts. Direct `tool_search` loads matching deferred tools for the next model request. To keep a single tool in the request, add this to your [configuration](configuration.md).

```json
{ "plugins": { "builtin.codemode": { "options": { "only": true } } } }
```

Use `coding` or `research` to try it. The setting hides other tools from the model and rejects direct calls to them. It grants no additional access. A profile without `codemode` has no tools in this mode.

## Limits and visibility

Each script runs in isolation. File and network access goes through the available tools. The script, each discovery request and each nested call count toward `max_tools`. Normal permissions, hooks and logging still apply.

The model sees the script's return value, console output and any error. Intermediate tool calls can still appear in your session history or editor. Review the result before sharing it.

Scripts have a default limit of 64 MB and 60 seconds, including time spent waiting for tools. Adjust `codemode_mem_mb` and `codemode_timeout_ms` in [configuration](configuration.md) if a large result exceeds these limits.
