import { Fragment } from "react"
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

const examples = [
  {
    title: "Explore a project",
    command: 'ada --read-only "How do I run the tests?"',
    steps: ["read README.md", "read package.json"],
    answer: "Run npm test from the project root. To watch a single file, run npm test -- --watch cart.test.ts.",
  },
  {
    title: "Fix a failing test",
    command: 'ada --mode ask "Fix the failing test and run it again"',
    steps: ["bash npm test", "edit src/cart.ts", "bash npm test"],
    answer: "The total counted each item once, regardless of quantity. I fixed the calculation in src/cart.ts. All 12 tests pass.",
  },
  {
    title: "Review a diff",
    command: 'git diff --cached | ada --profile tiny "Review this diff"',
    steps: [],
    answer: "The new discount can make the cart total negative. Cap the discount at the subtotal and add a test for a $10 coupon on a $5 order.",
  },
]

function Examples() {
  return <section aria-labelledby="profiles">
    <div className="section-head">
      <h2 id="profiles">Try a task</h2>
      <Link to="/docs/$slug" params={{ slug: "tasks" }} hash="profiles-and-workspaces">Compare profiles <span aria-hidden="true">→</span></Link>
    </div>
    <fieldset className="examples">
      <legend className="visually-hidden">Choose an example task</legend>
      {examples.map(({ title, command, steps, answer }, index) => <Fragment key={title}>
        <label>
          <input type="radio" name="task" value={title} defaultChecked={index === 0} />
          {title}
          <span aria-hidden="true">→</span>
        </label>
        <div className="sample">
          <Snippet code={command} label={title + " command"} />
          <div className="transcript">
            <h3>Example output</h3>
            {steps.map((step, i) => <div key={i}><span aria-hidden="true">●</span> {step}</div>)}
            <p>{answer}</p>
          </div>
        </div>
      </Fragment>)}
    </fieldset>
  </section>
}

const guides = [
  {
    slug: "providers", title: "Models",
    description: "Sign in with a subscription, use an API key or connect a local model through Ollama or LM Studio.",
    icon: "M2 2h12v3h-2V4H4v4h4v2H2zM6 6h8v8H6v-2h6V8H6z",
  },
  {
    slug: "permissions", title: "Permissions",
    description: "Start in read-only mode, approve changes one at a time or set rules for the tools you use every day.",
    icon: "M2 3h2V2h3v1h7v2H7v1H4V5H2zM2 7h7V6h3v1h2v2h-2v1H9V9H2zM2 11h3v-1h3v1h6v2H8v1H5v-1H2z",
  },
  {
    slug: "rewind", title: "Sessions",
    description: "Continue your last conversation with ada -c, branch from an earlier message or rewind file edits.",
    icon: "M6 1h5v1h2v2h1v2h1v5h-1v2h-2v1h-2v1H6v-1H4v-2h2v1h4v-1h2v-2h1V6h-1V4h-2V3H6v1H4v2h2v2H1V3h2v1h1V2h2zM7 5h2v3h2v2H7z",
  },
]

function Home() {
  return <>
    <Header home />
    <main className="wrap home" id="top">
      <section className="hero">
        <div className="intro">
          <h1><span>Headless</span><br />Agent<span className="cursor" aria-hidden="true" /></h1>
          <p>Ada reads code, edits files and runs tests from your terminal, editor or CI. You choose the model and permissions.</p>
          <Install />
          <div className="actions">
            <Link className="primary" to="/docs/$slug" params={{ slug: "getting-started" }} hash="first-run">
              Connect a model <span aria-hidden="true">→</span>
            </Link>
            <a href="#profiles">See examples <span aria-hidden="true">↓</span></a>
          </div>
        </div>
        <div className="illustration" dangerouslySetInnerHTML={{ __html: machine }} />
      </section>
      <Examples />
      <nav className="guides" aria-label="Guides">
        {guides.map(({ slug, title, description, icon }) => <Link key={slug} to="/docs/$slug" params={{ slug }}>
          <svg viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d={icon} /></svg>
          <h2>{title} <span aria-hidden="true">→</span></h2>
          <p>{description}</p>
        </Link>)}
      </nav>
      <nav className="integrations" id="integrations" aria-label="Integrations">
        <Link to="/docs/$slug" params={{ slug: "integrations" }}>Integrations</Link>
        <Link to="/docs/$slug" params={{ slug: "integrations" }} hash="cli">CLI</Link>
        <Link to="/docs/$slug" params={{ slug: "integrations" }} hash="terminal-status-and-resume">Rex</Link>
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
