# MCP

Configure servers in `.ada/mcp.json` or `~/.config/ada/mcp.json`. Use `command` for a stdio server and `url` for a remote one:

```json
{ "servers": {
    "github": { "command": "github-mcp", "args": ["stdio"],
      "env": { "GITHUB_TOKEN": { "keychain": "github" }, "GH_HOST": "github.com" } },
    "docs": { "url": "https://mcp.example.com/mcp",
      "headers": { "X-Api-Key": { "env": "DOCS_KEY" }, "X-Tenant": "acme" } },
    "tracker": { "url": "https://tracker.example.com/mcp",
      "oauth": { "scopes": ["issues:read"] } } } }
```

- **Secrets** in `env` and `headers` must be `{"keychain": "name"}` (stored with `ada secret set name`) or `{"env": "VAR"}`, optionally with a `"prefix"` like `"Bearer "`. Plaintext is rejected, and secret values are redacted from output.
- **Servers start lazily**, the first time one of their tools, resources or prompts is needed.
- **A project's servers serve sessions in that project.** A session whose directory is another project uses that project's `.ada/mcp.json` instead, and its stdio servers run there. The servers in `~/.config/ada/mcp.json` serve every session.
- **Stdio servers run in the sandbox** when it's on, like `bash`. Remote servers must use `https` (plain `http` only for localhost) and are off with `--no-net`.
- **Tool results and resource reads** pass text and supported images to the model. Audio and other binary data appear as short descriptions. If a tool returns only structured data, the model receives its JSON.
- **Server-specific content blocks** appear as JSON text alongside regular content in tool results and prompts.

If a startup MCP configuration is invalid, `ada doctor` identifies the file and the problem. You can still list, rewind and export your saved sessions.

Ada reads the user and launch project's MCP configuration at startup, and reads other project configurations when a session first uses them. Restart Ada after editing a file already loaded by the running process. If user and project servers share a name, both appear in listings. Calls to tools, prompt expansion and resource reads addressed by that name use the user's server.

## Protocol

ada speaks MCP **2026-07-28** (stateless per-request `_meta`, `server/discover`, `Mcp-Method` / `Mcp-Name` / `Mcp-Param-*` (`x-mcp-header`) routing headers, `ttlMs` / `cacheScope` caching, Multi Round-Trip Requests, `subscriptions/listen`, and the `io.modelcontextprotocol/tasks` extension) and automatically falls back to legacy handshake-based servers (`2025-11-25`, `2025-06-18`, `2025-03-26`).

Ada refreshes `server/discover` capabilities after a positive `ttlMs` expires. Initial discovery reports incompatible versions and surfaces explicit capability errors from HTTP servers. If a running server rejects a request's protocol version and advertises a compatible stateless version, Ada retries the request once.

An HTTP connection failure or authorization challenge during discovery is reported immediately. Ada skips plain text and JSON log messages from stdio servers. If a stdio server exits during discovery, Ada starts a fresh process for the legacy handshake. A process that exits during a later request is restarted on the next operation, with its unexpired resource caches retained.

When a legacy HTTP session expires, Ada establishes a new session and retries the rejected request once. The retry keeps the original arguments and any pagination cursor.

A tool catalog uses the shortest `ttlMs` supplied across its pages. A zero TTL refreshes the catalog on the next search. When every page omits the TTL, Ada reuses the catalog until the server reports a change or its configuration or credentials change. If a refresh fails, `tool_search` names the unavailable server and can still return tools cached for that configuration and credentials.

Resumed conversations use the current catalog for tools they already loaded. Use `tool_search` to discover the definitions again after a server invalidates its catalog.

Resource and prompt listings use the shortest `ttlMs` across their pages. Resource reads with a positive TTL can also be reused. Resource changes clear the resource list and its cached reads. Prompt changes refresh the prompt list, including slash-command arguments.

When an MCP server returns a task, Ada waits for the result before displaying a catalog, reading a resource, expanding a prompt or returning a tool result to the model.

## OAuth

Run `ada mcp login <server>` for a remote server that needs a login. ada opens the browser (and prints the URL), validates RFC 9207 `iss` and PKCE S256, then stores the tokens in your keychain (bound to the authorization server's issuer) and refreshes them as needed.

Client registration follows the MCP 2026-07-28 priority order:

1. `oauth.client_id` (pre-registered client; set `oauth.issuer` to pin the expected authorization server)
2. `oauth.client_metadata_url` (Client ID Metadata Document HTTPS URL, when advertised by the authorization server)
3. Dynamic Client Registration (`application_type: "native"`)

Set `ADA_NO_BROWSER=1` to only print the URL. If a server asks for additional scopes at runtime (`HTTP 403 insufficient_scope`), run `ada mcp login <server> --scope "<scopes>"` to step up while keeping previously granted scopes.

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

`ada mcp resources` and `ada mcp prompts` return a JSON object with a server name on each list entry. The `errors` field reports servers that failed. Specify a server with `ada mcp resources <server>` to fail the command if that server cannot list resources. `ada mcp prompt` returns the expanded messages with their roles and any images.

Run `ada mcp prompts` to list prompts from configured servers. During a conversation, enter `/mcp__server__prompt` followed by its arguments. ACP clients receive these commands and their argument hints after discovery.

ACP clients can give a session servers of its own with `mcpServers`; they run in the session's directory (see [Integrations](integrations.md)).
