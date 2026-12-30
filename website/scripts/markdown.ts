import { readdir, readFile } from "node:fs/promises"
import { join } from "node:path"
import { parseMarkdown, type ComarkPlugin } from "comark/core"
import { textContent, visit } from "comark/utils"
import { rank } from "../src/chapters.ts"
import { site, sourceInstallBase } from "../src/site.ts"

export function isInstallCommand(code: string) {
  if (code.trimEnd().includes("\n")) return false
  return (code.startsWith("curl ") && code.includes(sourceInstallBase + "/install.sh")) ||
    (code.startsWith("irm ") && code.includes(sourceInstallBase + "/install.ps1"))
}

// Comark exposes block lines but no inline offsets. Tag potential destinations in
// a parse-only copy, then edit only offsets that Comark resolved as links. This
// keeps the original tables, code, link titles and fragment spelling intact.
async function parsePage(source: string, href: (name?: string) => string) {
  const targets = /(\]\(\s*<?|\]:\s*<?)((?:\.\/)?([\w-]+)\.md(?=[#?)>\s]|$)|#)/g
  let marker = "ada-link:"
  while (source.includes(marker)) marker += "-"
  const marked = source.replace(targets, (_, open, path, _name, at) => `${open}${marker}${at}/${path}`)
  let heading: [number, number] | undefined
  const installers: number[] = []
  const doc = await parseMarkdown<ComarkPlugin[]>(marked, {
    plugins: [{
      name: "ada-docs",
      markdownItPost({ tokens }) {
        heading = tokens.find(t => t.type === "heading_open" && t.tag === "h1" && t.level === 0)?.map ?? undefined
        for (const t of tokens) {
          if (t.type === "fence" && t.map && isInstallCommand(t.content)) installers.push(t.map[0] + 1)
        }
      },
    }],
  })
  const h1 = doc.nodes.find(n => Array.isArray(n) && n[0] === "h1")
  if (!h1 || !heading) throw new Error("Expected a top-level documentation title")
  const title = textContent(h1).replace(new RegExp(`${marker}\\d+/`, "g"), "").trim()
  const links = new Set<number>()
  const position = new RegExp(`^${marker}(\\d+)/`)
  visit(doc, n => Array.isArray(n) && n[0] === "a", node => {
    if (typeof node === "string") return
    const match = position.exec(String(node[1].href))
    if (match) links.add(Number(match[1]))
  })
  const content = source.replace(targets, (raw, open, _path, name, at) => links.has(at) ? open + href(name) : raw)
  return { title, heading, lines: content.split("\n"), installers }
}

export async function docsFrontmatter(source: string) {
  const { title, heading: [start, end], lines } = await parsePage(source, name => name ? `/docs/${name}` : "#")
  lines.splice(start, end - start)
  return ["---", `title: ${JSON.stringify(title)}`, "---", ...lines].join("\n")
}

export async function markdownAssets(dir = "../docs", base = site.installBase) {
  const pages = (await readdir(dir)).filter(file => file.endsWith(".md"))
    .map(file => file.slice(0, -3)).sort((a, b) => rank(a) - rank(b))
  const docs = new Map<string, string>()
  const index = ["# Ada", "", "> " + site.description, "", "## Documentation", ""]
  for (const slug of pages) {
    const source = await readFile(join(dir, slug + ".md"), "utf8")
    const { title, lines, installers } = await parsePage(source, name => {
      if (name && !pages.includes(name)) throw new Error(`Unknown documentation link in ${slug}.md: ${name}.md`)
      return `${base}/docs/${name ?? slug + "#"}`
    })
    for (const i of installers) lines[i] = lines[i].replace(sourceInstallBase, base)
    index.push(`- [${title}](${base}/docs/${slug}.md)`)
    docs.set(`docs/${slug}.md`, lines.join("\n"))
  }
  docs.set("llms-full.txt", [...docs.values()].join("\n\n"))
  docs.set("llms.txt", index.join("\n") + "\n")
  return docs
}
