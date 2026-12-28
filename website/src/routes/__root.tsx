import { createRootRoute, HeadContent, Outlet, Scripts, useRouterState } from "@tanstack/react-router"
import { NotFound } from "../components/not-found"
import { site } from "../site"
import appCss from "../styles/app.css?url"
import archivo from "@fontsource-variable/archivo/files/archivo-latin-wdth-normal.woff2?url"
import plex from "@fontsource/ibm-plex-mono/files/ibm-plex-mono-latin-400-normal.woff2?url"

export const Route = createRootRoute({
  head: () => ({
    meta: [
      { charSet: "utf-8" },
      { name: "viewport", content: "width=device-width, initial-scale=1" },
      { title: site.title },
      { name: "description", content: site.description },
      { property: "og:type", content: "website" },
      { property: "og:site_name", content: site.name },
      { property: "og:title", content: site.title },
      { property: "og:description", content: site.description },
      { name: "twitter:card", content: "summary_large_image" },
      { name: "twitter:title", content: site.title },
      { name: "twitter:description", content: site.description },
      ...(site.url ? [
        { property: "og:url", content: site.url },
        { property: "og:image", content: site.image },
        { property: "og:image:width", content: "1200" },
        { property: "og:image:height", content: "630" },
        { property: "og:image:alt", content: site.title },
        { name: "twitter:image", content: site.image },
      ] : []),
    ],
    links: [
      { rel: "icon", type: "image/svg+xml", href: "/favicon.svg" },
      ...[archivo, plex].map(href => ({ rel: "preload", href, as: "font", type: "font/woff2", crossOrigin: "anonymous" as const })),
      { rel: "stylesheet", href: appCss },
    ],
  }),
  notFoundComponent: NotFound,
  component: Root,
})

function Root() {
  const static404 = useRouterState({ select: s => s.location.pathname === "/404" })
  return <html lang="en">
    <head>
      <HeadContent />
      <meta name="theme-color" content="#faf9f6" media="(prefers-color-scheme: light)" />
      <meta name="theme-color" content="#17151b" media="(prefers-color-scheme: dark)" />
    </head>
    <body>
      <Outlet />
      {!static404 && <Scripts />}
    </body>
  </html>
}
