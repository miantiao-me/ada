# Plugins

Use `/tools` to list tools and `/plugins` to inspect scripts, paths and disabled plugins.

## Official plugins

Your [profile](tasks.md#profiles-and-workspaces) sets the initial tool list. To add search to `tiny` and disable shell tools across profiles, edit `~/.config/ada/config.json`.

```json
{
  "plugins": {
    "builtin.search": { "enabled": true },
    "builtin.shell": { "enabled": false }
  }
}
```

| Plugin key | Tools |
| --- | --- |
| `builtin.filesystem` | `read`, `write`, `edit` |
| `builtin.search` | `grep`, `glob` |
| `builtin.shell` | `bash`, `bash_output`, `bash_kill` |
| `builtin.interaction` | `ask_user`, `wait_for`, `agent_message` |
| `builtin.agents` | `agent` |
| `builtin.discovery` | `tool_search` |
| `builtin.codemode` | [`codemode`](codemode.md#expose-only-codemode) |
| `builtin.web` | `web_fetch`, `web_search` |
| `builtin.history` | `history_search` |
| `builtin.mcp` | `list_mcp_resources`, `read_mcp_resource` |

Enabling a group can extend `tiny` or `research`. Custom tool lists, [permissions](permissions.md) and parent limits still apply. Keep `builtin.discovery` enabled for on-demand tools.

Disable [protocols](providers.md#protocol-plugins) or accounts by key. Disabling `provider.grok` leaves sign-out available. Disabling `provider.responses` affects both ChatGPT and Grok.

## User plugins

Load only trusted scripts. Plugins can register hooks and timers even with a limited tool list. They can also call models, contact approved hosts and start sub-agents.

| Scope | Location |
| --- | --- |
| Personal | `~/.config/ada/plugins/` |
| Project | `.ada/plugins/` in the active workspace after [project trust](security.md#trust-a-project) |
| One run | `ada --plugin ./notes.js` loads the script from the launch directory |

To try a command, save this as `notes.js`. Run `ada --plugin ./notes.js` and enter `/brief README.md`.

```js
ada.registerCommand({ name: "brief", prompt: "Summarize $1 in three bullets." })
```

Use `--no-plugins` to skip external plugins. [Hooks](hooks.md#trust) configured separately can still run. `/reload` stops plugin timers and model calls, then reloads scripts. Existing sub-agents can finish.

If a tool reads or writes the file in `input.path`, declare `access: { files: "read" }` or `access: { files: "write" }` in `ada.registerTool`. Ada orders conflicting calls in the same batch. Use `files: "workspace"` for a tool that reads across the workspace. These hints only affect scheduling. Each nested tool call still needs permission.

Plugins and [Codemode](codemode.md) run on MoeJS. Use `try`/`finally` for cleanup and pass large IDs as strings. Numbers beyond `Number.MAX_SAFE_INTEGER` can lose digits and `JSON.rawJSON` is unavailable. Error messages and stack locations follow MoeJS.

## Settings

For `github.js`, use `github` as the key. Save the token through stdin with `ada secret set github`.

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

- `enabled: false` skips directory scripts. An explicit `--plugin` still loads the file.
- `options` merge by key, with later settings winning.
- `net` lists allowed hosts. `example.com` includes subdomains. `*.example.com` covers only subdomains. `--no-net` blocks plugin requests.
- `secrets` accepts keychain or environment references with an optional prefix. Plaintext credentials are rejected.

Grant hosts and secrets only in personal `config.json` or `projects.json`. A project script needs its own `project:github` grants even if filenames match. Use `projects.json` to restrict them to one project.

Ada sends `User-Agent: ada/<version>` by default. To identify a plugin to an allowed service, pass `{ headers: { "User-Agent": "my-plugin/1.0" } }` as the second argument to `ada.fetch`. An empty value restores the default.

## Troubleshooting

Run `ada doctor plugins` to check settings. Add `--deep` in a trusted folder to load scripts. Compare recorded behavior with `ada replay SESSION_ID --plugin a.js --vs b.js`. Add `--deep` to include sub-agents.
