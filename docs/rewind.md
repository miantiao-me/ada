# Rewind

Run `ada log` or enter `/tree` in a conversation. Find the event just before the change you want to undo and copy its ID.

| Goal | In your shell | In a conversation |
| --- | --- | --- |
| Restore the conversation and tracked files | `ada rewind EVENT_ID` | `/rewind EVENT_ID` |
| Keep files as they are | `ada rewind EVENT_ID --no-files` | `/rewind EVENT_ID --no-files` |

Your next prompt starts a new branch. To keep working in both versions, [copy the conversation](#copy-a-conversation).

Ada tracks `write` and `edit`, including calls from sub-agents and Codemode. **Rewind cannot undo shell commands or remote actions.** It preserves file permissions and reports skipped files. If the workspace is unavailable, you can still rewind the conversation.

If you edited a file after Ada wrote it, Ada leaves your edits in place. The conversation has already moved. To overwrite those edits, back them up and follow the two commands in the conflict message. The second uses `--force`.

## Checkpoints

Find the ID with `ada sessions`. Import from the destination folder into a database without that ID, such as a new `restored.db`.

```sh
ada checkpoint export SESSION_ID session.json
ada --db restored.db checkpoint import session.json
ada --db restored.db sessions
```

A checkpoint includes conversations, sub-agents and file snapshots. Ada omits snapshots it flags as containing secrets. Keep the file private and under 1 GiB for import. Use the same model to preserve reasoning signatures and native tool history.

Export the parent to include a fork's inherited conversation. Import the parent before a child with its own events. A child without events can be imported first and resumed after the parent arrives.

Relative snapshots follow the destination folder. Paths containing `..` use their original location. Absolute paths must fall inside the workspace or a write root.

## Export a transcript

Run `ada export SESSION_ID markdown`, replacing `markdown` with `json` or `html` as needed. Review the active branch's conversation and guidance before sharing. Transcripts omit tool payloads, hidden reasoning, attachments and snapshots. Use a checkpoint to restore work.

## Copy a conversation

Find a point with `/tree`, then use `/fork EVENT_ID`. Omit the ID for the current position or add `--summary` for an extract of later messages. `/clone` preserves alternative branches too. Both switch to the copy.

```sh
ada fork SESSION_ID EVENT_ID
ada clone SESSION_ID
```

Open the returned ID with `ada -s NEW_ID`. Copies share the directory and leave files untouched. They exclude session approvals, running agents and undo history for the original files.
