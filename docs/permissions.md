# Permissions

To review edits before they happen, start `ada` and enter `/mode ask`. To inspect a folder without changing files, try `ada --read-only -p "Summarize the documents here"`.

## Permission modes

| Mode | Reads | Edits in the workspace | Shell, MCP, web |
|---|---|---|---|
| `auto` (default) | run | run | a reviewer model approves or blocks each call |
| `ask` | run | ask | ask |
| `yolo` | run | run | run |
| `read-only` | run | denied | shell and MCP tool calls denied in the main session, web requests ask by default |

A read-only sub-agent may use a shell if its profile includes one and the operating system can sandbox it. Use `--no-net` to block web tools. Your own [hooks](hooks.md#trust) can still run in read-only mode.

Writes outside the workspace and `write_roots` count as risky: `auto` sends them to the reviewer and `ask` asks you, whether they come from `write`, `edit` or a `bash` command that lists the directory in `write_paths`.

Set the mode with `permission_mode` in config, `-y` (auto), `--yolo` or `--read-only`, or `/mode ask|auto|yolo|read-only`. ACP clients can change their session mode during a turn. The next tool call uses the new mode. If Ada starts in read-only mode, every ACP session stays read-only. Every mode keeps your deny rules, and the OS sandbox when it's on. A repository's `.ada/config.json` can't set `yolo`: it gets `auto` instead.

When Ada offers a session approval, press `s` to allow the same operation again in that session. Press `y` to approve just once, `a` to save the displayed rule or Enter to decline. Session approvals stay in memory. Other ACP sessions have their own permission mode and approvals.

## Auto mode

In auto mode, reads and edits inside the write roots run without asking. A reviewer checks shell commands, MCP tools, web requests, writes outside those roots and edits to files that change what Ada, Git or your shell runs (`.ada/`, `.git/`, `~/.config/ada/`, `~/.bashrc` and similar).

The reviewer sees your messages, the agent's replies and tool calls, and how each call ended. Raw tool output is excluded from the review. Check proposed changes yourself when working with untrusted files or web pages. It blocks actions like these unless your own message asks for that specific action:

- deleting work that exists nowhere else (`rm -rf`, `git reset --hard`, `git clean -fd`)
- force-pushing, or changing where code is pushed or published
- running code downloaded from outside the project (`curl … | sh`)
- deploying, publishing, or writing to production or shared systems
- weakening security, or reading and copying credentials the task doesn't need

Sending secrets or private code outside the project, and turning off Ada's own review, permissions or sandbox, are blocked even when asked.

A blocked call doesn't run. The agent gets the reason and looks for another way. During a turn, Ada asks you after 3 consecutive blocks or 20 total blocks. Approving the call resumes auto mode. If the reviewer fails or gives no verdict, Ada asks you too. Ada denies calls that need confirmation when it has no interactive terminal or the CLI output format is `json` or `stream-json`.

Set `model_routes.decision` in your [user configuration](tasks.md#model-routing) to choose a reviewer. This setting takes precedence over `auto_mode.model`. Both kinds of reviewer can allow the action, block it or leave the decision to you.

- **Reasoning models** such as `openai/gpt-6.1-terra` receive the review policy and transcript as a chat request. A fast first pass can approve the action. A flagged or unclear answer gets a second review from the same model.
- **Decision models** receive a single structured choice question with the policy and transcript. Ada uses the returned choice directly. Missing or malformed answers require confirmation.

For [Jev through TypeSafe](https://docs.typesafe.ai/primitives/choice), set `TYPESAFE_API_KEY` and use `typesafeai/jev` for `jev-latest`, or pin a version such as `typesafeai/jev-1.14.0`. For [Jev through OpenRouter](https://openrouter.ai/docs/guides/community/jev), set `OPENROUTER_API_KEY` and use `openrouter/typesafe/jev-1.14`. A custom provider can select `api` as `typesafe-system-one` or `decisions`. Ada appends `/systemone` or `/decisions` to its `base_url`.

Without an explicit reviewer, Ada chooses a default using the session provider.

| Session provider | Reviewer |
|---|---|
| Anthropic, OpenCode Zen, OpenRouter | Claude Sonnet 5.5 |
| OpenAI | GPT-6.1 Terra |
| Google | Gemini Flash (latest) |
| DeepSeek | DeepSeek V4.1 Flash |
| anything else | the session's model |

Reviewer usage counts toward the turn. Reported costs or configured prices count toward `budget_usd`. Add the following settings to your own config to customize review rules.

```json
{ "auto_mode": {
    "model": "anthropic/claude-haiku-5-5",
    "environment": ["Our CI deploys from the main branch of github.com/acme/app", "Trusted bucket: s3://acme-artifacts"],
    "allow": ["Running database migrations against the local dev database"],
    "deny": ["Any command that touches the payments-prod cluster"] } }
```

`environment` describes where the agent works, `allow` lists actions to let through, and `deny` lists actions to always block. Each entry is a plain sentence.

## Permission rules

Rules under `permissions` in config allow, ask or deny tool calls ahead of time:

```json
{ "permissions": {
    "allow": ["bash(git status *)", "bash(git diff *)", "edit(src/**)", "web_fetch(domain:docs.rs)", "mcp__github__*"],
    "ask":   ["bash(git push *)"],
    "deny":  ["read(.env)", "bash(rm -rf *)", "web_search"] } }
```

A rule is `tool` or `tool(pattern)`. The tool name may use `*`.

- **Shell:** `bash(git status *)` matches the command; it also matches plain `git status`. Chained commands (`&&`, `||`, `;`, `|`) are allowed only if every part is, and denied if any part is. Commands with `$(...)`, backticks or `<(...)` are never auto-allowed.
- **Files:** `read(...)`, `write(...)` and `edit(...)` take path globs relative to the agent's working directory. Use an absolute path or `~/` to select another base. `edit` covers `write`. `read` covers `grep` and `glob`.
- **Web:** `web_fetch(domain:host)` matches the host and its subdomains.

Deny beats ask, and ask beats allow. Rules never loosen `read-only` mode, a sub-agent's own write roots or the sandbox. A file rule outside the workspace, like `edit(~/Downloads/**)`, covers `write` and `edit` there and `bash` calls that list the directory in `write_paths`.

In auto mode, rules apply before the reviewer: a deny rule blocks, an ask rule asks you, and an allow rule skips the review. Allow rules that would let any program run don't skip it: `bash`, `bash(*)`, an interpreter or wrapper with a wildcard (`bash(python *)`, `bash(timeout *)`), or a script runner (`bash(npm run *)`).

**"Always allow"** in an approval prompt applies the rules immediately and saves them to the project's entry in `projects.json`. If saving fails, Ada reports the error and keeps the approval for the running Ada process. A shell chain saves a rule for each program and subcommand. If the command requests additional write directories through `write_paths`, the same prompt includes them and saves an `edit(<dir>/**)` rule for each. File tools save a rule for the file's directory, and `web_fetch` saves one for the host. It isn't offered for commands that a prefix rule can't safely cover, such as redirects to files, `python -c`, `sudo` or `xargs`.
