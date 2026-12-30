import assert from "node:assert/strict"
import { mkdtemp, rm, writeFile } from "node:fs/promises"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { test } from "node:test"
import { docsFrontmatter, markdownAssets } from "./markdown.ts"

const base = "https://mirror.example"

test("Markdown assets and Fumadocs share titles and resolve only real links", async t => {
  const dir = await mkdtemp(join(tmpdir(), "ada-docs-"))
  t.after(() => rm(dir, { recursive: true, force: true }))
  const examples = [
    "~~~md", "# Not the title", "[missing](missing.md) [same](tasks.md#run)", "~~~", "",
    "    [indented](missing.md)", "", "`[inline](tasks.md#run)` ![image](missing.md)", "",
    "```md", "[installer](https://ada.agi.li/install.sh)", "```", "",
  ].join("\n")
  const body = (tasks: string, local: string, origin: string) => [
    `[same](${tasks}#run) [local](${local}#start) [external](https://example.org/tasks.md#run)`, "",
    "| Task |", "| --- |", `| [run](<${tasks}#run> \"Title\") |`, "",
    "[reference][ref]", "", `[ref]: ${tasks}#run`, "",
    "```sh", `curl -fsSL ${origin}/install.sh | sh`, "```", "",
  ].join("\n")
  const heading = "# Getting **started**\n"
  const source = examples + heading + body("tasks.md", "", "https://ada.agi.li").replace("<tasks.md", "<./tasks.md")
  const tasks = "# Tasks\n\n[Start](./getting-started.md#start)\n"
  await writeFile(join(dir, "tasks.md"), tasks)
  await writeFile(join(dir, "getting-started.md"), source)
  const files = await markdownAssets(dir, base)
  assert.deepEqual([...files.keys()], ["docs/getting-started.md", "docs/tasks.md", "llms-full.txt", "llms.txt"])
  const first = examples + heading + body(`${base}/docs/tasks`, `${base}/docs/getting-started`, base)
  const second = `# Tasks\n\n[Start](${base}/docs/getting-started#start)\n`
  assert.equal(files.get("docs/getting-started.md"), first)
  assert.equal(files.get("docs/tasks.md"), second)
  assert.equal(files.get("llms-full.txt"), `${first}\n\n${second}`)
  assert.ok(files.get("llms.txt")?.endsWith(`- [Getting started](${base}/docs/getting-started.md)\n- [Tasks](${base}/docs/tasks.md)\n`))
  assert.equal(await docsFrontmatter(source), `---\ntitle: "Getting started"\n---\n${examples}${body("/docs/tasks", "", "https://ada.agi.li")}`)
})

test("unknown documentation links fail the build with both file names", async t => {
  const dir = await mkdtemp(join(tmpdir(), "ada-docs-"))
  t.after(() => rm(dir, { recursive: true, force: true }))
  await writeFile(join(dir, "tasks.md"), "# Tasks\n\n[Missing](./missing.md#start)\n")
  await assert.rejects(markdownAssets(dir, base), /Unknown documentation link in tasks\.md: missing\.md/)
  await assert.rejects(docsFrontmatter("```md\n# Fake\n```"), /top-level documentation title/)
})
