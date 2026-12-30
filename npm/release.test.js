import assert from "node:assert/strict"
import { spawnSync } from "node:child_process"
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { dirname, join } from "node:path"
import { test } from "node:test"
import { fileURLToPath } from "node:url"
import { publishTag } from "./publish.ts"

const invalid = ["02.0.0", "2.0.0-01", "2.0.0-rc..1", "2.0.0-rc_1", "v2.0.0", " 2.0.0 ", "2.0.0+build.1"]

test("publishing requires a canonical version of the current CLI and distinguishes prereleases", () => {
  for (const version of [...invalid, "dev", "0.0.0-dev", "1.9.9", undefined]) {
    assert.throws(() => publishTag(version), /canonical npm version|previous CLI/)
  }
  assert.equal(publishTag("2.10.0"), "latest")
  for (const version of ["2.0.0-rc.1", "2.0.0-beta-2", "2.0.0-0"]) assert.equal(publishTag(version), "next")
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
