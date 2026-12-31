# Hooks

To get Linux desktop alerts for approvals and completed tasks, install `notify-send` and add this to `~/.config/ada/config.json`.

```json
{
  "hooks": {
    "notification": [{ "command": "notify-send Ada \"$ADA_MESSAGE\"" }]
  }
}
```

Restart Ada. Commands run in the session directory under the [sandbox](security.md#isolate-commands) when enabled.

## Choose an event

| Event | When it runs | Example use |
| --- | --- | --- |
| `session_start` | The first turn of each top-level session in this process, including on resume | Add project context |
| `user_prompt` | Before Ada sends a prompt | Block a prompt that contains sensitive data |
| `before_tool` | Before approval | Reject a command |
| `after_tool` | After a tool finishes | Format a file |
| `stop` | Before Ada finishes a turn | Ask Ada to address a failed check |
| `notification` | When approval is needed or a turn ends, including cancellation | Show a desktop alert |

Use `"matcher": "^(write|edit)$"` to limit a tool hook to file changes. Read `ADA_TOOL_NAME` and, when available, `ADA_FILE`. `timeout_ms` defaults to 60000. If a `before_tool` command times out, Ada blocks that tool call and reports the timeout to the model.

## Request a fix before finishing

A `stop` hook can run a project check. If it needs a fix, print a short explanation to stderr and exit with code `2`. Ada passes that feedback to the model for another step when the task budget allows. Exit with `0` and no output when the check passes.

For example, in a project that builds `dist/app`, add this hook to `.ada/config.json`.

```json
{
  "hooks": {
    "stop": [{ "command": "test -s dist/app || { echo 'Build dist/app and verify its output.' >&2; exit 2; }" }]
  }
}
```

Ada accepts up to eight requests to continue per turn. A `stop` hook runs while Ada is still active. For services that must [outlive Ada](tools.md#background-commands), also check them from a separate client after Ada exits.

## Trust

Personal hooks run even in read-only mode. Repository hooks in `.ada/config.json` need your approval, a personal `hook(<command>)` allow rule or `yolo` selected by you. Read-only mode requires an existing rule. Repositories cannot authorize their own hooks.

**Always allow** saves a single-line command in your `projects.json` for that workspace. The whole command must match, including literal wildcards.
