import { createFileRoute, Link } from "@tanstack/react-router"
import { Header } from "../components/header"
import { Install, Snippet } from "../components/install"
import { machine } from "../machine"
import { site } from "../site"

export const Route = createFileRoute("/")({ component: Home })

const examples = [
  ["ADE", "acp", "Keep a session open over ACP. Your client displays edits and asks for approval.", '{ "command": "ada", "args": ["acp"] }',
    "M3 4H21V20H3Z M3 9H21 M9 9V20"],
  ["Shell", "cli", "Run a single task. Read the answer on stdout and follow tool activity on stderr.", 'ada -p "Explain this repository"',
    "M4 5L11 12L4 19 M13 19H21"],
  ["CI", "ci", "Pipe in a task and collect a JSON result without saving the session.", "ada --read-only --no-save --prompt-file - --output-format json < review.txt",
    "M5 10V13Q5 18 10 18H15 M8 7H15 M2 4H8V10H2Z M15 4H21V10H15Z M15 15H21V21H15Z"],
]

function Home() {
  return <>
    <Header />
    <main className="wrap home">
      <section className="hero">
        <div className="intro">
          <h1>Headless<br />coding agent<span>.</span></h1>
          <p>Ada runs as a local process. Connect your ADE over ACP or stream JSON events to a shell script or CI job.</p>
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
        {examples.map(([label, hash, description, code, icon]) => <div className="example" key={label}>
          <h3>
            <Link to="/docs/$slug" params={{ slug: "integrations" }} hash={hash}>
              <svg aria-hidden="true" viewBox="0 0 24 24" stroke="currentColor" strokeWidth="1.7" fill="none" strokeLinejoin="round"><path d={icon} /></svg>
              {label}
            </Link>
          </h3>
          <p>{description}</p>
          <Snippet code={code} label={label + " example"} />
        </div>)}
      </section>
    </main>
    <footer className="wrap">
      <a href={site.repo + "/releases"}>Releases{site.version !== "dev" && " · " + site.version}</a>
      {site.binarySize && <span>Linux x64 · {site.binarySize}</span>}
      <a href={site.repo + "/blob/master/LICENSE"}>MIT License</a>
    </footer>
  </>
}
