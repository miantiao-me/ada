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
    label: "ADE", hash: "acp",
    icon: "┌─┬────┐\n│ │ <> │\n└─┴────┘",
    description: "Connect over ACP to review edits and approve commands in your editor.",
    code: '{"command": "ada", "args": ["acp"]}',
  },
  {
    label: "Shell", hash: "cli",
    icon: "┌──────┐\n│ >_   │\n└──────┘",
    description: "Run one task. Read the answer on stdout and follow tool activity on stderr.",
    code: 'ada -p "Summarize the meeting notes"',
  },
  {
    label: "CI", hash: "ci",
    icon: "┌─┐  ┌─┐\n│+├──┤✓│\n└─┘  └─┘",
    description: "Pipe in a review request and collect JSON without saving a session.",
    code: "ada --read-only --no-save --prompt-file - --output-format json < review.txt",
  },
]

function Home() {
  return <>
    <Header />
    <main className="wrap home">
      <section className="hero">
        <div className="intro">
          <h1><span>Headless</span><br />Agent<span className="cursor" aria-hidden="true" /></h1>
          <p>Research a question, organize files or write code. Run Ada locally from your shell or connect your app.</p>
          <Install />
          <Link className="start" to="/docs/$slug" params={{ slug: "getting-started" }} hash="first-run">
            Connect a model <span aria-hidden="true">→</span>
          </Link>
        </div>
        <div className="illustration" dangerouslySetInnerHTML={{ __html: machine }} />
      </section>
      <section className="examples" aria-labelledby="integrations">
        <div className="section-head">
          <h2 id="integrations">Integrations</h2>
          <Link to="/docs/$slug" params={{ slug: "integrations" }}>Integration guide <span aria-hidden="true">→</span></Link>
        </div>
        <div className="examples-grid">
          {examples.map(({ label, hash, icon, description, code }) => <div className="example" key={hash}>
            <h3>
              <Link to="/docs/$slug" params={{ slug: "integrations" }} hash={hash}>
                <span className="ascii-icon" aria-hidden="true">{icon}</span>
                {label}
              </Link>
            </h3>
            <p>{description}</p>
            <Snippet code={code} label={label + " example"} />
          </div>)}
        </div>
      </section>
    </main>
    <footer className="wrap">
      <div className="footer-links">
        <a href={site.repo + "/releases"}>Releases{site.version !== "dev" && " · " + site.version}</a>
        {site.binarySize && <span>Linux x64 · {site.binarySize}</span>}
        <a href={site.repo + "/blob/master/LICENSE"}>MIT License</a>
        <a href="#top">Back to top <span aria-hidden="true">↑</span></a>
      </div>
      <HalftoneLogo />
    </footer>
  </>
}
