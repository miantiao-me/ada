import type { Root } from "fumadocs-core/page-tree"
import { defineDocs } from "fumadocs-mdx/macro"

const docs = defineDocs({
  dir: "../docs",
  docs: { files: ["*.md", "!development.md"] },
})
export const content = docs.client()

const order = [
  "getting-started", "configuration", "providers", "permissions", "prompts", "tools",
  "rewind", "subagents", "codemode", "mcp", "hooks", "plugins", "integrations",
  "security", "architecture", "platforms",
]

const titles = import.meta.glob<{ title: string }>(["../../docs/*.md", "!../../docs/development.md"], {
  eager: true, import: "frontmatter", query: "?only=frontmatter",
})

function rank(slug: string) {
  const i = order.indexOf(slug)
  return i === -1 ? order.length : i
}

export const chapters = Object.entries(titles).map(([path, { title }]) => {
  const slug = path.slice("../../docs/".length, -3)
  return { type: "page" as const, name: title, slug, url: "/docs/" + slug }
}).sort((a, b) => rank(a.slug) - rank(b.slug))

export const tree: Root = { name: "Ada", children: chapters }
