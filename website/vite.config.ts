import { markdownAssets } from "./scripts/markdown.ts"
import { readFile } from "node:fs/promises"
import tailwindcss from "@tailwindcss/vite"
import { tanstackStart } from "@tanstack/react-start/plugin/vite"
import react from "@vitejs/plugin-react"
import { fumadocsMdx } from "fumadocs-mdx/vite"
import { defineConfig } from "vite"
import { site, sourceInstallBase } from "./src/site.ts"

export default defineConfig({
  server: { port: 3000 },
  preview: { host: "127.0.0.1" },
  define: {
    "process.env.ADA_SITE_URL": JSON.stringify(site.url),
    "process.env.ADA_VERSION": JSON.stringify(site.version),
    "process.env.ADA_BINARY_BYTES": JSON.stringify(process.env.ADA_BINARY_BYTES ?? ""),
  },
  plugins: [
    {
      name: "ada-docs",
      enforce: "pre",
      // Keep the repository's Markdown readable on GitHub, with a single source for page titles.
      transform: {
        order: "pre",
        filter: { id: /\/docs\/[^/]+\.md(?:\?|$)/ },
        handler(source) {
          return source.replace(/^# (.+)$/m, (_, title) => `---\ntitle: ${JSON.stringify(title)}\n---`)
        },
      },
    },
    fumadocsMdx({
      globalOptions: {
        mdxOptions: {
          rehypeCodeOptions: {
            themes: { light: "github-light", dark: "github-dark" },
            transformers: [{
              pre(node) {
                if (this.source.includes(sourceInstallBase + "/install.")) {
                  node.properties["data-install"] = this.source.trimEnd()
                }
              },
            }],
          },
        },
      },
    }),
    tailwindcss(),
    tanstackStart({
      prerender: {
        enabled: true,
        autoSubfolderIndex: false,
        crawlLinks: true,
        failOnError: true,
        filter: ({ path }) => !path.includes("#") && path !== "/docs" && path !== "/docs/",
      },
      pages: [{ path: "/404", prerender: { outputPath: "/404.html" } }],
    }),
    react(),
    {
      name: "ada-static-assets",
      apply: "build",
      applyToEnvironment: ({ name }) => name === "client",
      async generateBundle() {
        for (const [fileName, source] of await markdownAssets()) {
          this.emitFile({ type: "asset", fileName, source })
        }
        if (!site.url) return
        for (const fileName of ["install.sh", "install.ps1"]) {
          const script = await readFile("public/" + fileName, "utf8")
          this.emitFile({ type: "asset", fileName, source: script.replaceAll(sourceInstallBase, () => site.installBase) })
        }
      },
    },
  ],
})
