import assert from "node:assert/strict"
import { execFileSync } from "node:child_process"
import { createHash } from "node:crypto"
import { readFileSync } from "node:fs"
import { setTimeout } from "node:timers/promises"

const registry = "https://registry.npmjs.org"
const packages = JSON.parse(readFileSync("build/npm/packages.json", "utf8"))
const version = process.argv[2]
assert.match(version, /^\d+\.\d+\.\d+(-[\w.-]+)?$/)
assert.ok(parseInt(version, 10) >= 2, "ada 1.x belongs to the previous CLI")
const tag = version.includes("-") ? "next" : "latest"
const main = packages.at(-1)
assert.equal(main.name, "ada")
assert.deepEqual(packages.slice(0, -1).map((pkg: { name: string }) => pkg.name), Object.keys(main.optionalDependencies))

function digest(data: Uint8Array) {
  return "sha512-" + createHash("sha512").update(data).digest("base64")
}

// Only promote the entry point once every exact dependency is downloadable.
for (const { name, version: packed, dist } of packages) {
  assert.equal(packed, version)
  const file = "build/npm/" + dist.tarball
  const integrity = digest(readFileSync(file))
  assert.equal(integrity, dist.integrity, file)
  const url = `${registry}/${name.replace("/", "%2f")}/${version}`
  let response = await fetch(url)
  if (response.status === 404) {
    execFileSync("npm", ["publish", file, "--registry", registry, "--access", "public", "--tag", tag, "--ignore-scripts"], {
      stdio: "inherit",
    })
    for (const delay of [1000, 2000, 4000, 8000, 16000]) {
      await setTimeout(delay)
      response = await fetch(url)
      if (response.ok) break
    }
  }
  if (!response.ok) throw new Error(`${url}: HTTP ${response.status}`)
  const published = await response.json()
  assert.equal(published.dist.integrity, integrity, `${name}@${version} differs from the release artifact`)
  const tarball = await fetch(published.dist.tarball)
  if (!tarball.ok) throw new Error(`${published.dist.tarball}: HTTP ${tarball.status}`)
  assert.equal(digest(await tarball.bytes()), integrity)
  console.log(`Verified ${name}@${version}`)
}
