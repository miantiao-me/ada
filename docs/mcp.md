# MCP

Add local programs (`command`) or remote services (`url`) to `~/.config/ada/mcp.json`. For a project, use `.ada/mcp.json` and run `ada trust` after [reviewing the project](security.md#trust-a-project).

```json
{
  "servers": {
    "github": {
      "command": "github-mcp",
      "args": ["stdio"],
      "env": { "GITHUB_TOKEN": { "keychain": "github" } }
    },
    "docs": {
      "url": "https://mcp.example.com/mcp",
      "headers": { "X-Api-Key": { "env": "DOCS_KEY" } }
    },
    "tracker": {
      "url": "https://tracker.example.com/mcp",
      "oauth": { "scopes": ["issues:read"] }
    }
  }
}
```

- Replace the examples with your server settings. Supply secrets through `keychain` (`ada secret set github`) or `env`, optionally with `"prefix": "Bearer "`. Ada rejects plaintext secrets and redacts secret values in output.
- Restart after edits. `ada doctor` locates configuration errors. Project servers follow the session directory. Personal servers take precedence on name collisions.
- Local servers use the enabled sandbox and reconnect on demand after ten idle minutes. Remote servers require HTTPS except on localhost. `--no-net` disables remote servers.
- An [ACP editor](integrations.md#acp) can supply servers for a session and its children. Local servers start in the session directory.

## Calling tools

Run `ada mcp list`, then ask “Use tracker to list five open issues with links.” Ada connects on demand. Ask it to search again after tool changes.

Tool discovery waits up to 10 seconds per server. If one server is slow, you can still use tools from other servers. Tool calls have a two-minute default timeout. Adjust both limits in [configuration](configuration.md#access-and-tools). A timeout can leave remote work running.

Direct calls return text and supported images, or JSON for structured-only results. Audio and other binaries appear as descriptions. [Codemode](codemode.md) receives structured data when available and can return just the counts or fields you need.

Check the server and URL before answering a form or opening a browser. Enter JSON matching the form or type `yes` after the browser step. Ada declines requests without an interactive client.

## OAuth

Run `ada mcp login tracker` for browser sign-in and automatic token refresh. Set `ADA_NO_BROWSER=1` to print the URL. Request additional scopes with `ada mcp login tracker --scope "issues:read"`.

For registered clients, set `oauth.client_id` or an HTTPS `oauth.client_metadata_url`. Pin the authorization server with `oauth.issuer`.

## Commands

```
ada mcp list                          servers, status and auth
ada mcp login <server> [--scope <s>]  log in with OAuth
ada mcp logout <server>               forget stored tokens
ada mcp resources [server]            list resources
ada mcp read <server> <uri>           read a resource
ada mcp prompts                       list prompts
ada mcp prompt <server> <name> [arg=value ...]
```

Resource and prompt listings include server names and an `errors` field. Specify `ada mcp resources <server>` to fail on that server's error. `ada mcp prompt` expands messages with roles and images. In a conversation, use `/mcp__server__prompt` followed by arguments. ACP clients receive commands and argument hints after discovery.
