import assert from "node:assert/strict"
import { execFileSync } from "node:child_process"
import { readFileSync } from "node:fs"
import semver from "semver"
import { publishTag } from "../npm/publish.ts"

const [tag, draft] = process.argv.slice(2)
assert.ok(tag?.startsWith("v"), "Expected a release tag like v2.3.3")
publishTag(tag.slice(1))
const git = (...args: string[]) => execFileSync("git", args, { encoding: "utf8" })
const ref = `refs/tags/${tag}`
const message = draft ? readFileSync(draft, "utf8") : git("for-each-ref", "--format=%(contents:subject)%0a%0a%(contents:body)", ref)
const [name, ...parts] = message.trimEnd().replaceAll("\r\n", "\n").split("\n\n")
const prefix = `Ada ${tag} — `
assert.ok(name.startsWith(prefix) && name.slice(prefix.length).trim() && !name.includes("\n"), `Expected ${prefix}<summary>`)

const sections = ["## Before you upgrade", "## Highlights", "## Fixes", "## Known issues"]
assert.ok(parts.length, "Missing release notes")
let last = -1
for (let i = 0; i < parts.length; i += 2) {
  const index = sections.indexOf(parts[i])
  assert.ok(index > last, `Use these headings once, in order: ${sections.join(", ")}`)
  assert.ok(parts[i + 1]?.split("\n").every(line => /^- \S/.test(line)), `Expected bullets under ${parts[i]}`)
  last = index
}

const tags = git("tag", "--merged", draft ? "HEAD" : ref, "--list", "v*").trim().split("\n")
// A stable release covers changes since the last stable, including all its prereleases.
const previous = semver.maxSatisfying(tags, `<${tag}`)
assert.ok(previous, "Fetch the previous release tags before preparing notes")
const repo = `https://github.com/${process.env.GITHUB_REPOSITORY ?? "miantiao-me/ada"}`
const install = `[Installation](${repo}/blob/${tag}/docs/getting-started.md#install)`
const changes = `[Full changelog](${repo}/compare/${previous}...${tag})`
const body = [...parts, `${install} · ${changes}`].join("\n\n")
console.log(draft ? `${name}\n\n${body}` : JSON.stringify({ name, body }))
