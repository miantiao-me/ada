import { Link } from "@tanstack/react-router"
import { Header } from "./header"

// AsciiUI · 404 screen · https://asciiui.site/components/not-found/ (MIT, /asciiui.LICENSE.txt)
const art = [
  "██     ██   ▄███████▄   ██     ██",
  "██     ██   ██     ██   ██     ██",
  "██     ██   ██     ██   ██     ██",
  "█████████   ██     ██   █████████",
  "       ██   ██     ██          ██",
  "       ██   ██     ██          ██",
  "       ██   ▀███████▀          ██",
]
const numerals = [...art, ""].map((line, y) =>
  Array.from(line.padEnd(art[0].length + 1), (ch, x) =>
    ch === " " && "█▀▄".includes(art[y - 1]?.[x - 1] ?? " ") ? "░" : ch,
  ).join(""),
).join("\n")

export function NotFound() {
  return <>
    <Header />
    <main className="wrap lost">
      <pre role="img" aria-label="404">{numerals}</pre>
      <h1>Page not found</h1>
      <Link className="start" to="/">← Back to Ada</Link>
    </main>
  </>
}
