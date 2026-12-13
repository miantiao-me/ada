import { Link } from "@tanstack/react-router"
import { Header } from "./header"

export function NotFound() {
  return <>
    <Header />
    <main className="wrap lost">
      <h1>404<span>.</span></h1>
      <p>Page not found.</p>
      <Link to="/">Back to Ada →</Link>
    </main>
  </>
}
