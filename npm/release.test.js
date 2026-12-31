import assert from "node:assert/strict"
import { execFileSync, spawnSync } from "node:child_process"
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { dirname, join } from "node:path"
import { test } from "node:test"
import timers from "node:timers/promises"
import { fileURLToPath } from "node:url"
import { fetchPublished, publishTag } from "./publish.ts"

const invalid = ["02.0.0", "2.0.0-01", "2.0.0-rc..1", "2.0.0-rc_1", "v2.0.0", " 2.0.0 ", "2.0.0+build.1"]

test("publishing requires a canonical version of the current CLI and distinguishes prereleases", () => {
  for (const version of [...invalid, "dev", "0.0.0-dev", "1.9.9", undefined]) {
    assert.throws(() => publishTag(version), /canonical npm version|previous CLI/)
  }
  assert.equal(publishTag("2.10.0"), "latest")
  for (const version of ["2.0.0-rc.1", "2.0.0-beta-2", "2.0.0-0"]) assert.equal(publishTag(version), "next")
})

test("npm verification tolerates delayed publication and stops on other errors", async t => {
  const url = "https://registry.example/ada/2.3.4"
  let elapsed = 0
  t.mock.method(timers, "setTimeout", async ms => {
    elapsed += ms
    assert.ok(elapsed < 11 * 60_000, "npm verification did not time out")
  })
  const request = t.mock.method(globalThis, "fetch", async () =>
    new Response(null, { status: elapsed < 5 * 60_000 ? 404 : 200 }))
  assert.equal((await fetchPublished(url)).status, 200)

  request.mock.mockImplementation(async () => new Response(null, { status: 404 }))
  elapsed = 0
  await assert.rejects(fetchPublished(url), /HTTP 404/)

  request.mock.mockImplementation(async () => new Response(null, { status: 403 }))
  elapsed = 0
  await assert.rejects(fetchPublished(url), /HTTP 403/)
  assert.equal(elapsed, 0)
})

function fixture(t) {
  const cwd = mkdtempSync(join(tmpdir(), "ada-release-"))
  t.after(() => rmSync(cwd, { recursive: true, force: true }))
  mkdirSync(join(cwd, "dist"))
  const npm = process.env.npm_execpath ?? join(dirname(process.execPath), process.platform === "win32" ? "node_modules/npm/bin/npm-cli.js" : "npm")
  const run = (script, version) => spawnSync(process.execPath, [script, version], {
    cwd, encoding: "utf8",
    env: { HOME: cwd, USERPROFILE: cwd, npm_execpath: npm, npm_config_offline: "true" },
  })
  return { cwd, run }
}

test("release notes preserve Markdown and compare prereleases and stable versions separately", t => {
  const { cwd } = fixture(t)
  const env = { PATH: process.env.PATH, HOME: cwd, USERPROFILE: cwd, GITHUB_REPOSITORY: "example/ada", GIT_CONFIG_NOSYSTEM: "1" }
  const git = (...args) => execFileSync("git", ["-c", "user.name=Ada", "-c", "user.email=ada@example.com", ...args], { cwd, env })
  const script = join(import.meta.dirname, "../scripts/release-notes.ts")
  const run = (...args) => spawnSync(process.execPath, [script, ...args], { cwd, env, encoding: "utf8" })
  git("init", "-q")
  git("commit", "--allow-empty", "-qm", "fixture")
  for (const tag of ["v1", "v1.0.0", "v2.9.0", "v2.9.1-beta.1", "v2.10.0-rc.2"]) git("tag", tag)

  const body = "## Highlights\n\n- Resume with `ada -c`.\n\n## Fixes\n\n- Keep the draft."
  writeFileSync(join(cwd, "notes.md"), `Ada v1.9.9 — Previous CLI\n\n${body}\n`)
  assert.match(run("v1.9.9", "notes.md").stderr, /previous CLI/)
  for (const [tag, previous] of [
    ["v2.10.0-rc.10", "v2.10.0-rc.2"],
    ["v2.10.0", "v2.9.0"],
    ["v2.11.0-beta.1", "v2.10.0"],
  ]) {
    const name = `Ada ${tag} — Resume a session`
    writeFileSync(join(cwd, "notes.md"), `${name}\n\n${body}\n`)
    const preview = run(tag, "notes.md")
    assert.equal(preview.status, 0, preview.stderr)
    git("tag", "-a", "--cleanup=whitespace", "-F", "notes.md", tag)
    const release = run(tag)
    assert.equal(release.status, 0, release.stderr)
    const notes = JSON.parse(release.stdout)
    assert.equal(notes.name, name)
    assert.equal(preview.stdout, `${name}\n\n${notes.body}\n`)
    const repo = "https://github.com/example/ada"
    assert.equal(notes.body, `${body}\n\n[Installation](${repo}/blob/${tag}/docs/getting-started.md#install) · [Full changelog](${repo}/compare/${previous}...${tag})`)
  }

  for (const draft of [
    `Ada v2.9.0 — Old title\n\n${body}`,
    "Ada v2.11.0 — Empty\n\n## Fixes",
    `Ada v2.11.0 — Duplicate\n\n${body}\n\n${body}`,
    `Ada v2.11.0 — Out of order\n\n${body}\n\n## Before you upgrade\n\n- Back up sessions.`,
  ]) {
    writeFileSync(join(cwd, "notes.md"), draft)
    assert.equal(run("v2.11.0", "notes.md").status, 1)
  }
})

test("pack rejects invalid versions before cleanup and pins all optional packages to dev", t => {
  const { cwd, run } = fixture(t)
  mkdirSync(join(cwd, "node_modules"))
  symlinkSync(dirname(fileURLToPath(import.meta.resolve("semver"))), join(cwd, "node_modules/semver"), "junction")
  mkdirSync(join(cwd, "npm/bin"), { recursive: true })
  for (const file of ["build.ts", "package.json", "bin/ada.js", "native.js", "sdk.js", "sdk.d.ts"]) {
    copyFileSync(join(import.meta.dirname, file), join(cwd, "npm", file))
  }
  writeFileSync(join(cwd, "README.md"), "# Ada\n")
  for (const target of ["linux-x64", "linux-arm64", "darwin-arm64", "windows-x64.exe", "windows-arm64.exe"]) {
    writeFileSync(join(cwd, "dist/ada-" + target), "fixture")
  }
  const packed = run("npm/build.ts", "dev")
  assert.equal(packed.status, 0, packed.stderr)
  const manifest = join(cwd, "build/npm/packages.json")
  const packages = JSON.parse(readFileSync(manifest, "utf8"))
  assert.equal(packages.length, 6)
  const main = packages.at(-1)
  assert.equal(main.name, "ada")
  assert.equal(main.version, "0.0.0-dev")
  for (const pkg of packages.slice(0, -1)) {
    assert.equal(pkg.version, main.version)
    assert.equal(main.optionalDependencies[pkg.name], main.version)
  }
  for (const version of invalid) assert.match(run("npm/build.ts", version).stderr, /Usage: npm run pack:cli/)
  assert.deepEqual(JSON.parse(readFileSync(manifest, "utf8")), packages)
})

test("Homebrew only advances stable versions and rejects changes to existing hashes", t => {
  const { cwd, run } = fixture(t)
  const script = join(import.meta.dirname, "../scripts/homebrew.ts")
  const path = join(cwd, "Formula/ada.rb")
  const sums = join(cwd, "dist/checksums.txt")
  const targets = ["darwin-arm64", "linux-arm64", "linux-x64"]
  mkdirSync(join(cwd, "Formula"))
  writeFileSync(path, ['  release = "2.9.0"', ...targets.map(k => `    "${k}" => ""`)].join("\n"))
  const hashes = targets.map((target, i) => `${String(i).repeat(64)}  ada-${target}`)
  writeFileSync(sums, hashes.join("\n"))
  for (const version of [...invalid, "2.10.0-rc.1"]) assert.match(run(script, version).stderr, /stable release/)
  const update = run(script, "2.10.0")
  assert.equal(update.status, 0, update.stderr)
  const updated = readFileSync(path, "utf8")
  assert.ok(updated.includes('release = "2.10.0"'))
  for (const [i, target] of targets.entries()) assert.ok(updated.includes(`"${target}" => "${String(i).repeat(64)}"`))
  assert.equal(run(script, "2.10.0").status, 0)
  assert.match(run(script, "2.9.9").stderr, /downgrade/)
  writeFileSync(sums, hashes.join("\n").replace("0", "c"))
  assert.match(run(script, "2.10.0").stderr, /checksum change/)
  assert.equal(readFileSync(path, "utf8"), updated)
})
