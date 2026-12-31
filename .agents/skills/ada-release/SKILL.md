---
name: ada-release
description: Prepare Ada release notes and annotated tags, verify release assets and npm packages, and check Homebrew updates for stable releases.
---

# Release Ada

## Prepare the notes

1. From the repository root, set `tag` to the full `v` tag, including any prerelease suffix. Check that previous tags are available locally. Compare stable releases with the previous stable version. For a prerelease, prefer the previous prerelease of the same version, then the last stable release.
2. Verify user-visible changes against that comparison. Create `memos/` if needed and draft `memos/release.md` in English. Start with `Ada <tag> — <summary>`. Use a short sentence-case summary of what users can do.
3. Use only the sections that apply, in this order, each at most once. Separate the title, each heading and each list with a blank line. Write one `- ` bullet per line.
   - `## Before you upgrade` gives migration steps and replacement commands.
   - `## Highlights` describes new capabilities.
   - `## Fixes` describes the effects of fixes.
   - `## Known issues` gives workarounds.
4. Pin documentation links to the release tag. Omit commit lists and generic installation steps. Preview with `node scripts/release-notes.ts "$tag" memos/release.md` and verify the appended installation and comparison links.

## Tag and verify

- When tagging is requested, use `git tag -a --cleanup=whitespace -F memos/release.md "$tag"` to preserve Markdown headings. Read back the annotation with `node scripts/release-notes.ts "$tag"`.
- Pushing a `v*` tag triggers publication through `.github/workflows/release.yml`. Verify the published title, body and links against the preview.
- Keep the same GitHub Release assets for npm, Homebrew and mise. Preserve `ada-<platform>-<arch>` names, the Windows `.exe` suffix, gzip archives and `checksums.txt`. Keep `mise.toml` limited to development tools.
- With all five binaries and their gzip archives in `dist/`, run `node scripts/release-size.ts` to check sizes and dependencies. `npm run pack:cli -- "${tag#v}"` recreates `build/npm/`. Each optional `@agili/ada-*` dependency must match the `ada` version exactly.
- For stable releases, check the version and all three SHA256 values in the `homebrew` job summary before updating `Formula/ada.rb`. Leave the formula unchanged for prereleases.
