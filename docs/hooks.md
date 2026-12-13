# Hooks

Hooks run shell commands, or [plugin](plugins.md) handlers, at points in the agent loop:

```json
{ "hooks": {
    "after_tool": [{ "matcher": "write|edit", "command": "case \"$ADA_FILE\" in *.go) gofmt -w \"$ADA_FILE\";; esac" }],
    "stop":       [{ "command": "go test ./... >/dev/null 2>&1 || { echo 'the tests fail: fix them' >&2; exit 2; }", "timeout_ms": 300000 }],
    "notification": [{ "command": "notify-send ada \"$ADA_MESSAGE\"" }] } }
```

| Event | When | Can answer |
| --- | --- | --- |
| `session_start` | a session's first turn | `context` |
| `user_prompt` | before the model sees a message | `block`, `context` |
| `before_tool` | before a tool call is approved | `deny`, `input` (rewritten) |
| `after_tool` | after a tool runs | `content` (replace), `append` |
| `stop` | the agent is about to finish | `continue` (keep working, up to 8 times per turn) |
| `notification` | an approval is waiting, or a turn ends (including cancellation) | nothing |

Use a command string for a hook without options. Set `matcher` to match a tool name with a regular expression.

## Input and output

A hook gets the event as JSON on stdin, with `ADA_HOOK_EVENT` and `ADA_SESSION_ID` in its environment. Tool hooks also get `ADA_TOOL_NAME` and, if the input has a path, `ADA_FILE`. Notification hooks get `ADA_MESSAGE` when the event includes a message.

For `after_tool`, `content` keeps up to 64 KiB from the beginning and end of a long result, with a marker showing how many bytes were left out.

- **Exit `0`:** a JSON object on stdout is the answer. For `session_start` and `user_prompt`, plain text becomes `context`.
- **Exit `2`:** stderr is the message. It denies the tool, blocks the prompt, appends to the tool result, or sends the agent back to work.
- **Any other exit:** reported and ignored.

A blocked prompt and any startup hook context stay in the session log on an inactive branch.

Ada loads hooks from its launch configuration and runs them in the active session's working directory. Hooks run in the sandbox when it's on. Set `timeout_ms` between 1,000 and 1,800,000 milliseconds. The default is 60 seconds.

## Trust

Hooks in your own config run as written, including in read-only mode. A repository hook in `.ada/config.json` can run with your approval, a matching `hook(<command>)` rule from your own config, or `yolo` mode you selected. In read-only mode, repository hooks require an existing allow rule. The repository's own rules and `permission_mode` can't approve its hooks.

Choose **Always allow** for a single-line hook to save the command for that workspace in your own `projects.json`. The rule matches the full command and treats wildcard characters literally.
