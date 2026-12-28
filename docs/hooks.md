# Hooks

Hooks run a command when something happens in Ada. For example, on a Linux desktop with `notify-send` installed, add this to `~/.config/ada/config.json` to get a notification when a task finishes or needs approval.

```json
{
  "hooks": {
    "notification": [
      { "command": "notify-send Ada \"$ADA_MESSAGE\"" }
    ]
  }
}
```

Restart Ada after changing hook settings. Run only commands you trust. They run in the current session's working directory and use the [sandbox](security.md#isolate-commands) when it is enabled.

## Choose an event

| Event | When it runs | Example use |
| --- | --- | --- |
| `session_start` | On the first turn | Add project context |
| `user_prompt` | Before Ada sends a prompt | Block a prompt that contains sensitive data |
| `before_tool` | Before approval | Reject a command |
| `after_tool` | After a tool finishes | Format a file |
| `stop` | Before Ada finishes a turn | Ask Ada to address a failed check |
| `notification` | When approval is needed or a turn ends, including cancellation | Show a desktop alert |

To apply a tool hook only to file changes, set `"matcher": "^(write|edit)$"` on the hook. The command receives the tool name in `ADA_TOOL_NAME` and the file path in `ADA_FILE` when available. Set `timeout_ms` to limit how long a command can run. The default is 60 seconds.

## Trust

Hooks in your own config run as written, including in read-only mode. A repository hook in `.ada/config.json` can run with your approval, a matching `hook(<command>)` rule from your own config, or `yolo` mode you selected. In read-only mode, repository hooks require an existing allow rule. The repository's own rules and `permission_mode` can't approve its hooks.

Choose **Always allow** for a single-line hook to save the command for that workspace in your own `projects.json`. The rule matches the full command and treats wildcard characters literally.
