# Plugins

Use the plugins included with Ada or load a trusted JavaScript file. In a conversation, enter `/tools` to see available tools and `/plugins` to inspect loaded scripts and any disabled plugins.

## Official plugins

The [profile](tasks.md#profiles-and-workspaces) you choose sets the initial tool list. To add local search to `tiny` and turn off shell commands across profiles, add these settings to `~/.config/ada/config.json`.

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

Explicitly enabling a group can add tools to `tiny` or `research`. Custom tool lists, [permissions](permissions.md) and parent restrictions still apply. Keep `builtin.discovery` enabled to find tools on demand.

You can also disable [model providers](providers.md#protocol-plugins). For example, setting `"provider.grok": { "enabled": false }` in `plugins` disables Grok sign-in, model listing, requests and usage checks. You can still sign out. Disabling `provider.responses` affects both ChatGPT and Grok subscriptions.

## User plugins

Only load scripts you trust. Plugins can run hooks, contact approved hosts, use models and start sub-agents. A profile limits available tools, but a script can still register hooks and timers.

| Scope | Where to put a script |
| --- | --- |
| All projects | `~/.config/ada/plugins/` |
| Current project | `.ada/plugins/` in the folder where you start Ada, after [project trust](security.md#trust-a-project) |
| One run | `ada --plugin ./notes.js` |

Use `ada --no-plugins` to skip external scripts and keep the official plugins. To apply changes to a script, type `/reload`. Ada stops the old script's timers and model calls. Sub-agents it already started can finish.

## Settings

Use the filename without `.js` as the key under `plugins`. For a plugin named `github.js` that needs a repository name and API access, your user configuration might include the following settings.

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

| Setting | What it controls |
| --- | --- |
| `enabled` | `false` skips a script in a plugins directory. An explicit `--plugin` flag still loads it. |
| `options` | Plugin-specific settings. Later configuration files take precedence for each key. |
| `net` | Hosts the plugin may contact. `example.com` includes subdomains. `*.example.com` covers subdomains only. |
| `secrets` | A keychain entry or environment variable for each credential, with an optional prefix. Use `ada secret set github` with the token on stdin for the example above. |

The example grants access to your user plugin. To grant network or secret access to a trusted project script named `github.js`, use `project:github` for those grants in your own settings. The same filename in a project does not inherit a user script's grants. Use the project's entry in `projects.json` to limit grants to that project.

Grant network and credential access only in your own `config.json` or `projects.json`. Repository settings cannot grant either. Ada rejects plaintext credentials. Use `--no-net` to block outbound plugin requests.

## Troubleshooting

If a tool is missing, check `/plugins` for its script path and `/tools` for the current profile. Run `ada doctor plugins` to check configuration. In a trusted folder, `ada doctor plugins --deep` also loads scripts.

To compare two plugin versions against a saved session, run `ada replay SESSION_ID --plugin a.js --vs b.js`. Ada compares the recorded conversation, tool results and policy decisions. Add `--deep` to include sub-agents.
