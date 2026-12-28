import { createFileRoute, Link } from "@tanstack/react-router"
import pixel from "@fontsource/vt323/files/vt323-latin-400-normal.woff2?url"
import { HalftoneLogo } from "../components/halftone-logo"
import { Header } from "../components/header"
import { Install, Snippet } from "../components/install"
import { machine } from "../machine"
import { site } from "../site"

export const Route = createFileRoute("/")({
  head: () => ({
    links: [{ rel: "preload", href: pixel, as: "font", type: "font/woff2", crossOrigin: "anonymous" }],
  }),
  component: Home,
})

const profiles = [
  { name: "tiny", title: "Ask a question", task: "Explain recursion in one sentence" },
  { name: "research", title: "Find setup steps", task: "Summarize the setup steps in README.md" },
  { name: "coding", title: "Fix a test", task: "Fix the failing test and rerun it" },
]

function Home() {
  return <>
    <Header />
    <main className="wrap home" id="top">
      <section className="hero">
        <div className="intro">
          <h1><span>Headless</span><br />Agent<span className="cursor" aria-hidden="true" /></h1>
          <p>Ask Ada to explore a project, edit code or run tests from your terminal, editor or CI. You choose the model and permissions.</p>
          <Install />
          <Link className="start" to="/docs/$slug" params={{ slug: "getting-started" }} hash="first-run">
            Connect a model <span aria-hidden="true">→</span>
          </Link>
        </div>
        <div className="illustration" dangerouslySetInnerHTML={{ __html: machine }} />
      </section>
      <section aria-labelledby="profiles">
        <div className="section-head">
          <h2 id="profiles">Try a task</h2>
          <Link to="/docs/$slug" params={{ slug: "tasks" }} hash="profiles-and-workspaces">Compare profiles <span aria-hidden="true">→</span></Link>
        </div>
        <div className="examples-grid">
          {profiles.map(({ name, title, task }) => <div className="example" key={name}>
            <h3>{title}</h3>
            <Snippet code={`ada --profile ${name} -p "${task}"`} label={name + " example"} />
          </div>)}
        </div>
      </section>
      <nav className="integrations" id="integrations" aria-label="Integrations">
        <Link to="/docs/$slug" params={{ slug: "integrations" }}>Integrations</Link>
        <Link to="/docs/$slug" params={{ slug: "integrations" }} hash="cli">CLI</Link>
        <Link to="/docs/$slug" params={{ slug: "integrations" }} hash="acp">Editors (ACP)</Link>
        <Link to="/docs/$slug" params={{ slug: "integrations" }} hash="ci">CI</Link>
        <Link to="/docs/$slug" params={{ slug: "integrations" }} hash="sdks">SDKs</Link>
      </nav>
    </main>
    <footer className="wrap">
      <div className="footer-links">
        <a href={site.repo + "/releases"}>Releases{site.version !== "dev" && " · " + site.version}</a>
        <a href={site.repo + "/blob/main/LICENSE"}>MIT License</a>
        <a href="#top">Back to top <span aria-hidden="true">↑</span></a>
      </div>
      <HalftoneLogo />
    </footer>
  </>
}
