import { execFileSync } from "node:child_process"
import { appendFileSync, statSync } from "node:fs"
import { join } from "node:path"

const folder = process.argv[2] ?? "dist"
const budgets = {
  "darwin-arm64": [20, 8],
  "linux-arm64": [22, 9.5],
  "linux-x64": [24, 10.5],
  "windows-arm64.exe": [22, 9.5],
  "windows-x64.exe": [24, 10.5],
}
const lines = ["### Release sizes (MiB)", "", "Target | Binary / limit | gzip / limit | Modules", "---|---:|---:|---:"]
const failures: string[] = []
for (const [target, limits] of Object.entries(budgets)) {
  const path = join(folder, "ada-" + target)
  const info = execFileSync("go", ["version", "-m", path], { encoding: "utf8" })
  const [os, arch] = target.replace(".exe", "").split("-")
  const expected = ["GOOS=" + os, "GOARCH=" + (arch === "x64" ? "amd64" : arch), "CGO_ENABLED=1"]
  if (!expected.every(setting => info.includes("\tbuild\t" + setting + "\n"))) {
    failures.push(target + " has unexpected platform or CGO settings")
  }
  const modules = [...info.matchAll(/^\s*dep\t(\S+)/gm)].map(m => m[1])
  if (!modules.includes("github.com/mattn/go-sqlite3") || modules.includes("modernc.org/sqlite")) {
    failures.push(target + " has unexpected SQLite dependencies")
  }
  const sizes = ["", ".gz"].map((suffix, i) => {
    const size = statSync(path + suffix).size / 2 ** 20
    if (size > limits[i]) failures.push(target + suffix + " exceeds " + limits[i] + " MiB")
    return size.toFixed(2) + " / " + limits[i]
  })
  lines.push([target, ...sizes, modules.length].join(" | "))
}

const base = process.env.BASE
if (base && !/^0+$/.test(base)) {
  const diff = execFileSync("git", ["diff", "-U0", base, "--", "go.mod"], { encoding: "utf8" })
  const changes = diff.split("\n").filter(line => /^[+-]\s+\S+\s+v\d/.test(line))
  if (changes.length) lines.push("", "### Module changes", "```diff", ...changes, "```")
}
const report = lines.join("\n") + "\n"
console.log(report)
if (process.env.GITHUB_STEP_SUMMARY) appendFileSync(process.env.GITHUB_STEP_SUMMARY, report)
if (failures.length) throw new Error(failures.join("\n"))
