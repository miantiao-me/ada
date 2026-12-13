# Codemode

With `codemode`, the model runs a JavaScript snippet that chains tool calls, instead of making one call per step:

```js
const files = (await tools.bash({ command: "git ls-files '*.ts'" })).split("\n");
for (const f of files.slice(0, 20)) console.log(f, (await tools.read({ path: f })).length);
return await tools.mcp__github__list_issues({ state: "open" });
```

- Each script runs in a fresh isolate with no filesystem or network access of its own.
- Every tool call inside it is approved and recorded like a normal call.
- Use `tools.name(input)` or `tools.call("name", input)` for registered tools, including plugin tools. A failed call throws an error with its result in `error.toolResult`.
- Follow up with an existing child using `tools.agent({to, task})` or stop it with `tools.agent({to, stop: true})`. Use the direct `agent` tool to start a new child.
- The result shows how many tool calls were dispatched and the estimated peak heap from MoeJS.
- Limits: 64 MB of memory and 60 s in total (`codemode_mem_mb`, `codemode_timeout_ms`).
