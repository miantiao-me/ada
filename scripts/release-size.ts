import { execFileSync } from "node:child_process"
import { appendFileSync, statSync } from "node:fs"
import { join } from "node:path"

const folder = process.argv[2] ?? "dist"
const limitsMiB = { "": 40, ".gz": 15 }
const targets = ["darwin-arm64", "linux-arm64", "linux-x64", "windows-arm64.exe", "windows-x64.exe"]
const lines = ["### Release sizes (MiB)", "", "Target | Binary / limit | gzip / limit | Modules", "---|---:|---:|---:"]
const failures: string[] = []
for (const target of targets) {
  const path = join(folder, "ada-" + target)
  const info = JSON.parse(execFileSync("go", ["version", "-m", "-json", path], { encoding: "utf8" }))
  const [os, arch] = target.replace(".exe", "").split("-")
  const settings = Object.fromEntries(info.Settings.map(({ Key, Value }: { Key: string, Value: string }) => [Key, Value]))
  if (settings.GOOS !== os || settings.GOARCH !== (arch === "x64" ? "amd64" : arch) || settings.CGO_ENABLED !== "1") {
    failures.push(target + " has unexpected platform or CGO settings")
  }
  const modules = info.Deps.map(({ Path }: { Path: string }) => Path)
  if (!modules.includes("github.com/mattn/go-sqlite3") || modules.includes("modernc.org/sqlite")) {
    failures.push(target + " has unexpected SQLite dependencies")
  }
  const sizes = Object.entries(limitsMiB).map(([suffix, limit]) => {
    const size = statSync(path + suffix).size / 2 ** 20
    if (size > limit) failures.push(target + suffix + " exceeds " + limit + " MiB")
    return size.toFixed(2) + " / " + limit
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
