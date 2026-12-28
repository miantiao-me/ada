# MCP

Connect Ada to services such as an issue tracker or a documentation search engine. Add a server to `.ada/mcp.json` for one project or `~/.config/ada/mcp.json` for all projects. Use `command` for a local program or `url` for a remote service. Replace the sample names and addresses with your server's settings.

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
- Run `ada trust` after [reviewing a project](security.md#trust-a-project) to enable its servers.
- Servers start when you first use a tool, resource or prompt. Ada releases a local stdio server after ten idle minutes and reconnects on demand. A call in progress keeps its connection.
- A server may ask for form data or a browser action. Verify the server and URL before responding. In the terminal, enter JSON matching the displayed form or type `yes` after completing the browser step. Ada declines a request if no interactive client is available.
- **A project's servers serve sessions in that project.** A session whose directory is another project uses that project's `.ada/mcp.json` instead, and its stdio servers run there. The servers in `~/.config/ada/mcp.json` serve every session.
- **Stdio servers run in the sandbox** when it's on, like `bash`. Remote servers must use `https` (plain `http` only for localhost) and are off with `--no-net`.
- **Tool results and resource reads** pass text and supported images to the model. Audio and other binary data appear as short descriptions. If a tool returns only structured data, the model receives its JSON.
- **Server-specific content blocks** appear as JSON text alongside regular content in tool results and prompts.

If a startup MCP configuration is invalid, `ada doctor` identifies the file and the problem. You can still list, rewind and export your saved sessions.

Ada reads the user and launch project's MCP configuration at startup, and reads other project configurations when a session first uses them. Restart Ada after editing a file already loaded by the running process. If user and project servers share a name, both appear in listings. Calls to tools, prompt expansion and resource reads addressed by that name use the user's server.

## Calling tools

Run `ada mcp list` to check the server, then describe the task in a conversation. For a server named `tracker`, try “Use tracker to list the first five open issues, with a link to each one.” Ada finds tools on demand. If a server changes its tool list, ask Ada to search again.

[Codemode](codemode.md) can filter a large result before the model sees it. For example, ask for the number of issues per owner. When the server supplies both text and structured results, Codemode uses the structured data. Direct calls use the text and supported images.

## OAuth

For a server with browser sign-in, run `ada mcp login tracker` using the server name from your configuration. Ada opens a browser, saves the credentials and refreshes them as needed. Set `ADA_NO_BROWSER=1` to print only the sign-in URL.

If your service requires a registered client, set `oauth.client_id` or supply the HTTPS `oauth.client_metadata_url` supported by the service. Use `oauth.issuer` to pin the expected authorization server. If an operation needs more permissions, request only the additional scopes with `ada mcp login tracker --scope "issues:read"`.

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

An [ACP editor](integrations.md#acp) can also supply servers for a single session and its sub-agents. Local servers start in the session directory.
