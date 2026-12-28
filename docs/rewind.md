# Rewind

Use `ada log` to find an event, then rewind the conversation and tracked files. The next prompt creates a branch.

```sh
ada log
ada rewind EVENT_ID
ada rewind EVENT_ID --no-files  # move only the conversation
```

In a conversation, use `/rewind EVENT_ID`. Ada tracks `write` and `edit`, including sub-agent and Codemode calls. **Shell changes are outside this history.**

Rewind reapplies changes on the target branch, preserves file permissions and reports files it cannot restore. It skips files you changed after Ada wrote them. Add `--force` only to overwrite those edits. An unavailable workspace still allows conversation rewind.

## Checkpoints

```sh
ada checkpoint export SESSION_ID session.json
ada checkpoint import session.json
```

A version 2 `ada-checkpoint` contains sessions, sub-agents and file snapshots. Ada omits snapshots containing secrets. Keep the same model to preserve reasoning signatures and native tool history.

Export the parent to include a fork's inherited conversation. Import the parent before a child with its own events. A child without events can be imported first and resumed after the parent arrives.

Import from the destination workspace. Relative snapshots follow that directory, including nested Windows paths. Paths containing `..` use their original location. Absolute-only snapshots require a workspace or write root containing the path.

## Export a transcript

Run `ada export SESSION_ID markdown`, replacing `markdown` with `json` or `html` as needed. Review the active branch's conversation and guidance before sharing. Transcripts omit tool payloads, hidden reasoning, attachments and snapshots. Use a checkpoint to restore work.

## Copy a conversation

Find a point with `/tree`, then use `/fork EVENT_ID`. Omit the ID for the current position or add `--summary` for an extract of later messages. `/clone` preserves alternative branches too. Both switch to the copy.

```sh
ada fork SESSION_ID EVENT_ID
ada clone SESSION_ID
```

Open the returned ID with `ada -s NEW_ID`. Copies share the directory and leave files untouched. They exclude session approvals, running agents and undo history for the original files.
