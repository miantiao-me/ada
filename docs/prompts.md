# Prompts, commands and skills

## Project instructions

Put project conventions in `AGENTS.md` in the workspace. Put personal instructions in `~/.config/ada/AGENTS.md`. Ada includes both when starting a conversation.

File tools also load instructions from directories along the path to a file or search root. If an edit reveals new instructions, Ada pauses so the model can read them before trying again. Keep each file within 32 KiB and the combined instructions within 128 KiB. Edits pause if the rules exceed these limits.

Shell commands use the workspace instructions. Ada does not inspect paths inside shell scripts.

## Mentions

- `@path` attaches a file. `@path:10-20` attaches a range, `@dir/` a listing, `@image.png` the image.
- Use `@"my notes.md"` for paths with spaces. Put the line range inside the quotes, as in `@"my notes.md:10-20"`.
- Use `ada --file <path> -p <prompt>` if the path contains both whitespace and a double quote, or the file name ends in a line range such as `#L2`.
- Up to 20 files and 1 MB are attached. Files a `read(...)` deny rule covers are skipped.
- In a resumed session, relative paths you type resolve from the session's saved directory. Use an absolute path to attach a file from another directory.

## Built-in commands

- `/compact [focus]` summarizes older context while keeping the recent conversation verbatim. The command records a compaction event in the session. Compaction also happens automatically as the context fills up (see [Context](tools.md#context)).
- Run `ada sessions` to list session IDs. Use `/resume <session>` or `ada -s <session>` from any directory. A resumed session uses its last model when available. Choose another with `-m` at launch or `/model provider/model` during a conversation.
- `/mcp__server__prompt args` runs an MCP prompt.

## Custom commands

Put Markdown files in `~/.config/ada/commands/` or `.ada/commands/`. `review.md` becomes `/review`, and `git/commit.md` becomes `/git:commit`.

```markdown
---
description: Review a change for bugs
argument-hint: <path>
model: openai/gpt-6.2-sol
---
Review the changes in $1 for correctness bugs. Context: $ARGUMENTS
```

`$ARGUMENTS` is everything after the command, and `$1`..`$9` are its words. Quotes group words, and a missing word expands to an empty string. Without placeholders, the arguments are appended. When names match, the project command replaces the user command, and a plugin command takes precedence over both.

A command's optional `model` applies to that turn. The session history records the model the command ran on. CLI summaries and one-shot results report the session's selected model.

## Skills

A skill is a folder with a `SKILL.md` (frontmatter `name` and `description`, then instructions) and any files it uses. By default Ada looks in `~/.agents/skills/`, `~/.config/ada/skills/`, `.agents/skills/` and `.ada/skills/` (a later skill replaces an earlier one of the same name).

You can configure skill discovery in `~/.config/ada/config.json`, `.ada/config.json`, or `~/.config/ada/projects.json`:

```json
{
  "skills": {
    "shared_roots": false,
    "exclude": ["noisy-skill"],
    "roots": ["~/team-skills", "tools/skills"]
  }
}
```

- `shared_roots`: set to `false` to skip `~/.agents/skills/` and `.agents/skills/`. A repository's `.ada/config.json` may disable shared roots, but cannot re-enable them after your user config disabled them.
- `exclude`: skill names to suppress across all roots. Exclusions accumulate across config files so a repository cannot clear your exclusions.
- `roots`: additional skill directories, scanned after the built-in roots. Paths from `.ada/config.json` are restricted to subdirectories inside the project.

Run `ada doctor` to inspect loaded skills, active roots, and any broken symlinks, unreadable targets, missing `SKILL.md` files, or invalid frontmatter.

The system prompt lists each skill's name, description and path, and the model reads its `SKILL.md` when a task matches. You can also run one directly with `/name task`. `/skills` lists them.

Commands, skill names and descriptions, and agent profiles load at startup. Run `/reload` after changing them. Calling a skill reads its current `SKILL.md` instructions.
