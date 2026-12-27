import assert from "node:assert/strict"
import { execFile, execFileSync } from "node:child_process"
import { once } from "node:events"
import { copyFileSync, createReadStream, mkdtempSync, readFileSync, rmSync } from "node:fs"
import { createServer } from "node:http"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { promisify } from "node:util"

const packages = JSON.parse(readFileSync("build/npm/packages.json", "utf8"))
const { version } = packages.at(-1)
const expected = version === "0.0.0-dev" ? "dev" : version
const installed = new Set<string>()

// Let npm resolve the real tarballs without fetching the public package of the same name.
const registry = createServer((req, res) => {
  const key = decodeURIComponent(req.url!.slice(1))
  for (const pkg of packages) {
    if (key === pkg.name) {
      const dist = { ...pkg.dist, tarball: `${url}/${pkg.dist.tarball}` }
      res.setHeader("Content-Type", "application/json")
      res.end(JSON.stringify({ "dist-tags": { latest: version }, versions: { [version]: { ...pkg, dist } } }))
      return
    }
    if (key === pkg.dist.tarball) {
      installed.add(pkg.name)
      createReadStream(join("build/npm", key)).pipe(res)
      return
    }
  }
  res.writeHead(404).end()
})
registry.listen(0, "127.0.0.1")
await once(registry, "listening")
const address = registry.address()
assert.ok(address && typeof address === "object")
const url = `http://127.0.0.1:${address.port}`
const temp = mkdtempSync(join(tmpdir(), "ada-npm-"))
const env = {
  ...Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^ADA_/i.test(key))),
  HOME: temp, USERPROFILE: temp,
  XDG_CONFIG_HOME: join(temp, "config"), XDG_DATA_HOME: join(temp, "data"),
  ADA_RELEASES_URL: "invalid", ADA_OFFLINE: "1",
}
try {
  const npm = (...args: string[]) => promisify(execFile)(process.execPath, [
    process.env.npm_execpath!, "--registry", url, "--cache", join(temp, "cache"),
    "--ignore-scripts", "--no-audit", "--no-fund", ...args,
  ], { cwd: temp, env })
  await npm("install", "--global", "--prefix", temp, `ada@${version}`)
  assert.deepEqual(installed, new Set(["ada", `@agili/ada-${process.platform}-${process.arch}`]))
  const ada = process.platform === "win32" ? join(temp, "ada") : join(temp, "bin/ada")
  execFileSync("bash", ["tests/smoke.sh", ada.replaceAll("\\", "/"), expected], { stdio: "inherit", env })
  await npm("install", "--prefix", temp, `ada@${version}`)
  copyFileSync("npm/sdk.test.js", join(temp, "sdk.test.mjs"))
  await promisify(execFile)(process.execPath, ["--test", "sdk.test.mjs"], { cwd: temp, env })
  const { stdout } = await npm("exec", "--yes", "--", `ada@${version}`, "update", "--check")
  assert.ok(stdout.includes(expected.includes("-") ? "npx ada@next" : "npx ada@latest"), stdout)
} finally {
  registry.close()
  rmSync(temp, { recursive: true, force: true })
}
