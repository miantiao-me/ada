import { Link } from "@tanstack/react-router"
import type { ReactNode } from "react"
import { wordmark } from "../../../assets/brand.ts"
import { site } from "../site"

export function Header({ menu }: { menu?: ReactNode }) {
  return <header className="bar">
    <div className="wrap">
      <Link to="/" className="brand" aria-label="Ada home" dangerouslySetInnerHTML={{ __html: wordmark }} />
      <nav aria-label="Main">
        <Link to="/docs/$slug" params={{ slug: "getting-started" }} aria-current={menu ? "true" : undefined}>
          <span aria-hidden="true">[</span> Docs <span aria-hidden="true">]</span>
        </Link>
        <a href={site.repo}>GitHub <span aria-hidden="true">↗</span></a>
        {menu}
      </nav>
    </div>
  </header>
}
