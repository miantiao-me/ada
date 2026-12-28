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
  { name: "tiny", description: "Answer from the text you supply. Start with a short prompt and no tools.", task: "Explain recursion in one sentence" },
  { name: "coding", description: "Edit files, run tests and delegate a question to a research agent.", task: "Fix the failing test and rerun it" },
  { name: "research", description: "Read files and search the web for evidence. Keep the workspace read-only.", task: "Compare the proposals in notes/" },
]

const examples = [
  {
    label: "Editor", hash: "acp",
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
          <p>Compare documents, fix code or automate a review from your terminal or editor. Choose which tools Ada can use for each task.</p>
          <Install />
          <Link className="start" to="/docs/$slug" params={{ slug: "getting-started" }} hash="first-run">
            Connect a model <span aria-hidden="true">→</span>
          </Link>
        </div>
        <div className="illustration" dangerouslySetInnerHTML={{ __html: machine }} />
      </section>
      <section className="examples" aria-labelledby="profiles">
        <div className="section-head">
          <h2 id="profiles">Agent profiles</h2>
          <Link to="/docs/$slug" params={{ slug: "tasks" }} hash="profiles-and-workspaces">Profile guide <span aria-hidden="true">→</span></Link>
        </div>
        <div className="examples-grid">
          {profiles.map(({ name, description, task }) => <div className="example" key={name}>
            <h3>{name}</h3>
            <p>{description}</p>
            <Snippet code={`ada --profile ${name} -p "${task}"`} label={name + " example"} />
          </div>)}
        </div>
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
        <a href={site.repo + "/blob/main/LICENSE"}>MIT License</a>
        <a href="#top">Back to top <span aria-hidden="true">↑</span></a>
      </div>
      <HalftoneLogo />
    </footer>
  </>
}
