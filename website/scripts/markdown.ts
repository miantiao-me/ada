import { readdir, readFile } from "node:fs/promises"
import { rank } from "../src/chapters.ts"
import { site, sourceInstallBase } from "../src/site.ts"

export async function markdownAssets() {
  const pages = (await readdir("../docs")).filter(file => file.endsWith(".md") && file !== "development.md")
    .map(file => file.slice(0, -3)).sort((a, b) => rank(a) - rank(b))
  const docs = new Map<string, string>()
  const base = site.installBase
  const index = ["# Ada", "", "> " + site.description, "", "## Documentation", ""]
  for (const slug of pages) {
    const source = (await readFile("../docs/" + slug + ".md", "utf8"))
      .replaceAll(sourceInstallBase + "/install.", base + "/install.")
      .replace(/\]\(([\w-]+)\.md(#.*?)?\)/g, (_, name, hash = "") => {
        const url = pages.includes(name) ? base + "/docs/" + name : site.repo + "/blob/master/docs/" + name + ".md"
        return "](" + url + hash + ")"
      })
      .replace(/\]\(#/g, "](" + base + "/docs/" + slug + "#")
    const title = source.split("\n", 1)[0].slice(2).trim()
    index.push(`- [${title}](${base}/docs/${slug}.md)`)
    docs.set(`docs/${slug}.md`, source)
  }
  docs.set("llms-full.txt", [...docs.values()].join("\n\n"))
  docs.set("llms.txt", index.join("\n") + "\n")
  return docs
}
