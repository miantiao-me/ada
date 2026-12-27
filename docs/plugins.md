# Plugins

Plugins are JavaScript files in `.ada/plugins/` or `~/.config/ada/plugins/`, or passed with `--plugin`. Each file runs as a classic script. Plugins can add tools, hooks, prompts, commands and agent profiles, keep timers, reach the network, call models and start sub-agents:

```js
ada.registerTool(
  {
    name: "word_count",
    description: "Count words",
    deferred: true,
    input_schema: { type: "object", properties: { text: { type: "string" } } },
  },
  async ({ text }, ctx) => `${text.split(/\s+/).length} words`,
); // string | {content, is_error}

ada.on("before_tool", ({ name, input }) => {
  // deny or rewrite a call
  if (name === "bash" && /rm -rf/.test(input.command)) return { deny: "not here" };
});
ada.on("before_model", ({ messages }) => {
  /* return { messages } to transform context */
});
ada.on("after_tool", ({ name, content }) =>
  name === "bash" ? { append: "remember to run the tests" } : undefined,
);
ada.registerPrompt("style", "Answer briefly.");
ada.registerCommand({
  name: "fix-issue",
  argument_hint: "<number>",
  prompt: "Fix GitHub issue #$1 and add a test.",
});
ada.registerTool({ name: "git_status" }, (_, ctx) =>
  ada.tools.call("bash", { command: "git status" }, { session_id: ctx.session_id }),
);
```

A tool handler gets the input and `ctx`: `{session_id, agent, call_id}` for the agent that called it.
`ada.tools.call` can call tools registered by the same plugin or another one. Pass `{session_id: ctx.session_id}` to use the active session's workspace and permissions and record the call in its history. Calls without an active session ID use the launch workspace and the current permission mode.
When a `write` or `edit` records a file snapshot, the result includes `files`. Each entry gives the absolute `path`, the workspace-relative `rel` when available, and the `before` and `after` SHA-256 hashes. `before` is `null` when the call creates the file.
Tool names use letters, digits, underscores and hyphens. Names in use by Ada, a server in your user MCP configuration or another plugin cannot be registered again. Registering a prompt with the same ID in one plugin replaces its text in place.

A slash command takes its definition from the latest registration. When that plugin unloads, its command is removed.

`ada.log` and `console.log`, `info`, `warn`, `error` and `debug` emit notices prefixed with the plugin name. They appear in the terminal. With `--output-format stream-json`, startup logs go to stderr and logs during the turn arrive as notice events.

Plugins and Codemode run directly in MoeJS. The `using` and `await using` declarations are unsupported. Use `try`/`finally` for cleanup. For a `DisposableStack` or `AsyncDisposableStack`, call `stack.dispose()` or `await stack.disposeAsync()` in the `finally` block.

## Settings

`ada.version` contains the running version (for example, `ada/0.1.22`). Ada loads project plugins from its launch workspace and shares their state across sessions and projects. When a plugin loads, `ada.config` provides its workspace path (`cwd`), model, permission mode, plugin name and options. At CLI startup, `ada.config.model` reflects the launch settings even when a turn resumes with the session's last-used model. Use `/reload` to reload plugins with the terminal's current model and permission mode.

`plugins` in [config](configuration.md) holds settings per plugin, keyed by its file name without `.js`:

```json
{
  "plugins": {
    "github": {
      "options": { "repo": "acme/api" },
      "net": ["api.github.com"],
      "secrets": { "token": { "keychain": "github", "prefix": "Bearer " } }
    },
    "noisy": { "enabled": false }
  }
}
```

| Key       | Meaning                                                                                                                                                                                                    |
| --------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `enabled` | `false` skips a plugin found in a plugins directory. `--plugin` files always load.                                                                                                                         |
| `options` | any JSON object, read as `ada.config.options`. Later files win key by key.                                                                                                                                  |
| `net`     | hosts `ada.fetch` may reach: `example.com` covers its subdomains, `*.example.com` only the subdomains. Only your own `config.json` and `projects.json` grant hosts; a repository's `.ada/config.json` can't. |
| `secrets` | credentials `ada.fetch` sends for the plugin: `{"keychain": "name"}` (stored with `ada secret set name`) or `{"env": "VAR"}`, with an optional `"prefix"`. Plaintext is rejected. Only your own config files declare them. |

Use one credential reference per secret. Secret names use ASCII letters, digits, underscores, dots and hyphens.

`/plugins` shows each loaded plugin's path, source hash, registered tools, hooks and prompts, and estimated JavaScript heap usage and limit. It also lists plugins disabled by config.

## Timers

`setTimeout`, `setInterval`, `clearTimeout` and `clearInterval` work as in browsers. ACP processes timers while connected. In line mode, expired timers fire when a turn or browser sign-in resumes processing. Intervals are at least 10 ms apart, delays are capped at 24 hours, and a plugin may hold 10,000 timers. A synchronous callback error reports a notice and the remaining timers keep running. Cancelling a turn preserves the plugin's state and timers.

## Network

```js
const r = await ada.fetch("https://api.github.com/repos/acme/api/issues", {
  method: "POST",
  headers: { authorization: ada.secret("token") }, // "Bearer <the keychain value>"
  body: { title: "Flaky test" }, // objects are sent as JSON
  timeout_ms: 30000,
});
r.url; // the original URL, including any secret placeholders
r.status;
r.ok;
r.headers["content-type"];
r.body;
r.json();
```

`ada.fetch` reaches only the hosts in the plugin's `net` setting, and nothing with `--no-net` or `network: false`.

`ada.secret(name)` returns a placeholder, `{{secret:name}}`, not the credential. `ada.fetch` puts the value in its place, in the URL path or query, a header or the body, as it sends the request, so the plugin's code never holds it and can't pass it anywhere else. The value is redacted from the response (`[REDACTED:github.token]`) and from tool output. `ada.secret` throws for a name the config doesn't declare. It doesn't follow redirects: a `3xx` comes back with its `location` header. Bodies are capped at 8 MB. A body that isn't UTF-8 comes back base64-encoded, with `encoding: "base64"`. Timeouts run from 1 to 120 s, 1 s by default.

## Model calls

```js
const r = await ada.llm.complete({
  system: "Answer in one word.",
  prompt: "Is this diff risky?", // or messages: [{role, content}]
  model: "small", // "provider/model", "small", or the session's model
  max_tokens: 1024,
  effort: "low",
  session_id: ctx.session_id,
}); // optional
r.text;
r.stop_reason;
r.model;
r.usage; // {tokens_in, tokens_out, cache_read, cost_usd}
```

Calls use your configured credentials. If you omit `model`, the call uses the running session's model when you supply its `session_id`, or the current default model otherwise. `"small"` is the provider's small model, the one session titles use. Fast mode follows the current default setting. A call made for a running session counts toward that turn's `budget_usd` and is cancelled with the session.

## Sub-agents

```js
ada.registerTool(
  {
    name: "second_opinion",
    description: "Review the change in a fresh context",
  },
  async ({ focus }, ctx) => {
    const a = await ada.agents.spawn(
      { type: "explore", task: `Review the diff, focusing on ${focus}.` },
      { session_id: ctx.session_id },
    );
    return a.report; // also a.is_error, a.child, a.usage
  },
);
```

`ada.agents.spawn` takes the [`agent` tool's](subagents.md#the-agent-tool) input and starts a sub-agent for a running session, as if that session's agent had called the tool. The same checks, profile limits and `before_tool` hooks apply, and the child's session is linked to the parent's. `context: "fork"` is only for agents the model starts. It throws when the agent can't start; a child that fails returns `is_error: true`.

## Safety

- **Hooks:** the [hook events](hooks.md) plus `before_model`. Plugin hooks run in registration order before shell hooks. Hooks registered during an event take effect on later events. They can only make a call stricter, and a hook that throws blocks the call. In `before_model` messages, a `tool_result` has text in `content` and may carry `images` or `attachments`. Each media entry provides `media_type`, base64 `data` and an optional `name`.
- **Isolation:** each plugin runs in its own runtime, capped at `plugin_mem_mb` (default 128). One synchronous run of plugin code may take 30 s.
- **Reloading:** `/reload` unloads each plugin and everything it registered, drops its timers, stops its model calls, then loads the plugins from disk again. It reports why a plugin failed to load and how many plugins were unloaded, loaded or failed. A sub-agent the plugin started keeps running and its report is recorded on its session.

More examples are in `tests/fixtures/plugins/`.

## Replay

Test a plugin change against a real session without running anything:

```sh
ada replay <session> --plugin a.js --vs b.js
```

ada feeds the recorded model replies and tool results through both plugin sets and reports how the context differs: size, policy blocks, compactions and where the two first diverge. `--deep` replays sub-agents too. Both variants use the branch and child-session history captured when replay starts. The comparison follows the order of model calls in each variant. Fresh child session IDs in the context can count as a difference. A follow-up that targets an old child session ID returns `no such agent` in deep replay.

During a replay, `ada.llm.complete` returns a placeholder and `ada.agents.spawn` doesn't start agents.
