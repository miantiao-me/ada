# Prompts, commands and skills

## Project instructions

Put shared instructions in the workspace's `AGENTS.md` and personal instructions in `~/.config/ada/AGENTS.md`. Ada reads both at startup.

File tools also load instructions along the path to a file or search root. Edits pause for new rules or if instructions exceed 32 KiB per file or 128 KiB total. Shell commands use workspace instructions only.

## Mentions

| Attach | Example |
| --- | --- |
| File or image | `@notes.md`, `@image.png` |
| Lines | `@notes.md:10-20`, `@"my notes.md:10-20"` |
| Directory listing | `@notes/` |
| Ambiguous filename such as `notes#L2` | `ada --file notes#L2 -p "Summarize"` |

Mention up to 20 files per prompt. Ada resolves paths from the saved session folder and skips denied reads.

Attached text shares a 1 MiB limit. For large files, select lines or ask Ada to continue past the [preview](tools.md#long-output). [Images](platforms.md#limitations), PDFs and audio have separate limits.

## Built-in commands

- `/compact [focus]` summarizes older [context](tools.md#context).
- `ada sessions` lists IDs. Use `/resume SESSION_ID` or `ada -s SESSION_ID` to continue with the last available model. Override with `/model provider/model` or `-m`.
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

`$ARGUMENTS` keeps the original text. `$1` through `$9` select words, respecting quotes and backslash escapes. For example, `/review "my file.go" #42` sets `$1` to `my file.go` and `$2` to `#42`. Use single quotes around paths containing backslashes. Variables and shell commands stay literal. Missing words expand to empty strings. Without placeholders, Ada appends arguments. Plugin commands override project commands, which override personal commands.

Commands and skills use YAML between two `---` lines. Give each field a unique name. Quote text that contains `: ` or a space followed by `#`, and quote bracketed hints such as `argument-hint: '[file]'`.

A command's `model` applies to one turn. History records that model. CLI summaries report the session selection.

## Skills

Give each skill a folder containing `SKILL.md` with `name` and `description` in the frontmatter and instructions below. Ada searches `~/.agents/skills/`, `~/.config/ada/skills/`, `.agents/skills/` and `.ada/skills/` in order. Later matches win.

Customize discovery in [configuration](configuration.md).

```json
{
  "skills": {
    "shared_roots": false,
    "exclude": ["noisy-skill"],
    "roots": ["~/team-skills", "tools/skills"]
  }
}
```

- `shared_roots: false` skips both `.agents/skills/` directories.
- `exclude` collects names across settings. `roots` adds directories after standard locations.
- A repository cannot restore excluded names, re-enable shared roots or add paths outside the project.

Use `/skills` to list skills, `/name task` to invoke one and `ada doctor skills` to diagnose missing files or invalid metadata. The model sees names, descriptions and paths, then reads instructions on demand. Run `/reload` after changing commands, profiles or skill metadata.
