# Rewind

Rewinding moves a session back to an earlier point and puts your files back the way they were. Your next prompt starts a new branch from there.

```sh
ada log                     # the session's event tree
ada rewind <event>          # rewind to an event (or /rewind <event> in a conversation)
ada rewind <event> --force  # also overwrite files you changed since
ada rewind <event> --no-files   # move the conversation only
```

- Every `write` and `edit` is tracked, including those by sub-agents and Codemode.
- Changes made by shell commands are not tracked.
- A file you edited since ada last wrote it is left alone and reported, unless you pass `--force`.
- Rewind preserves existing file permissions. A write permission error appears in the restore failure list.
- You can rewind the conversation while its workspace link is unavailable. Rewind reports any files it could not restore.
- Rewinding onto another branch reapplies that branch's changes.

## Checkpoints

```sh
ada checkpoint export <session> session.json
ada checkpoint import session.json
```

A checkpoint holds the session, its sub-agents and the file snapshots. Snapshots containing secrets are left out. Use the same model to preserve reasoning signatures and native tool history.

To move a forked sub-agent, export its parent session so the checkpoint includes the conversation it inherited. If the sub-agent has its own events, import the parent before importing the sub-agent on its own. You can import a fork with no events first and resume it after importing the parent.

Run `ada checkpoint import` from the destination workspace. Rewind uses that directory for workspace-relative snapshots, including nested paths from Windows checkpoints. A relative path containing `..` uses the original path recorded in the checkpoint.

Snapshots with only an absolute path can be restored inside the workspace or a configured write root.

## Export a transcript

Use `ada export SESSION_ID markdown`, `ada export SESSION_ID json` or `ada export SESSION_ID html`. The transcript includes conversation text and steering on the active branch. It omits tool payloads, hidden reasoning, attachments and file snapshots. Check the text for sensitive content before sharing.

For a restorable archive use `ada checkpoint export`. Ada imports and exports `ada-checkpoint` version 2.
