import { createFileRoute, notFound, useHydrated } from "@tanstack/react-router"
import { use, type ComponentProps } from "react"
import { RootProvider } from "fumadocs-ui/provider/tanstack"
import { DocsLayout } from "fumadocs-ui/layouts/notebook"
import { SidebarTrigger } from "fumadocs-ui/layouts/notebook/slots/sidebar"
import { DocsBody, DocsPage, DocsTitle, EditOnGitHub } from "fumadocs-ui/layouts/notebook/page"
import mdx from "fumadocs-ui/mdx"
import { Header } from "../../components/header"
import { useInstallBase } from "../../components/install"
import { chapters, content, tree } from "../../docs"
import { site, sourceInstallBase } from "../../site"
import docsCss from "../../styles/docs.css?url"

export const Route = createFileRoute("/docs/$slug")({
  loader: async ({ params }) => {
    const page = chapters.find(p => p.slug === params.slug)
    if (!page) throw notFound()
    await content.getPage(page.slug + ".md")!.preload()
    return page
  },
  head: ({ loaderData }) => {
    const title = (loaderData?.name ?? "Docs") + " · Ada"
    return {
      links: [{ rel: "stylesheet", href: docsCss }],
      meta: [
        { title },
        { property: "og:title", content: title },
        { name: "twitter:title", content: title },
        ...(site.url && loaderData ? [{ property: "og:url", content: site.url + loaderData.url }] : []),
      ],
    }
  },
  component: Documentation,
})

function DocsHeader() {
  const hydrated = useHydrated()
  return <Header menu={
    <SidebarTrigger disabled={!hydrated} className="contents-toggle" aria-label="Contents">
      <svg width="22" height="22" viewBox="0 0 22 22" stroke="currentColor" strokeWidth="1.75" aria-hidden="true">
        <path d="M2 5H20M2 11H20M2 17H20" />
      </svg>
    </SidebarTrigger>
  } />
}

function Code({ "data-install": install, ...props }: ComponentProps<"pre"> & { "data-install"?: string }) {
  const base = useInstallBase()
  if (!install) return <mdx.pre {...props} />
  return <mdx.pre {...props}><code><span className="line">{install.replace(sourceInstallBase, base)}</span></code></mdx.pre>
}

const components = {
  ...mdx,
  pre: Code,
  a({ href = "", ...props }: ComponentProps<"a">) {
    const match = /^([\w-]+)\.md(#.*)?$/.exec(href)
    if (match) {
      const chapter = chapters.find(p => p.slug === match[1])
      href = chapter ? chapter.url + (match[2] ?? "") : site.repo + "/blob/master/docs/" + href
    }
    return <mdx.a href={href} {...props} />
  },
}

function Documentation() {
  const { slug, name } = Route.useLoaderData()
  const { body: Body, toc } = use(content.getPage(slug + ".md")!.load())
  return <RootProvider theme={{ enabled: false }} search={{ enabled: false }}>
    <DocsLayout
      tree={tree}
      nav={{ mode: "top" }}
      slots={{ header: DocsHeader }}
      sidebar={{ collapsible: false }}
      themeSwitch={{ enabled: false }}
    >
      <DocsPage
        toc={toc}
        full={!toc?.length}
        tableOfContent={{ single: true, style: "block" }}
        tableOfContentPopover={{ style: "block" }}
        breadcrumb={{ enabled: false }}
      >
        <noscript>
          <details className="fallback-nav">
            <summary>Contents</summary>
            {chapters.map(p => <a key={p.url} href={p.url}>{p.name}</a>)}
          </details>
        </noscript>
        <DocsTitle>{name}</DocsTitle>
        <DocsBody><Body components={components} /></DocsBody>
        <EditOnGitHub href={`${site.repo}/edit/master/docs/${slug}.md`} />
      </DocsPage>
    </DocsLayout>
  </RootProvider>
}
