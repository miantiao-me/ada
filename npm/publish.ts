import assert from "node:assert/strict"
import { execFileSync } from "node:child_process"
import { createHash } from "node:crypto"
import { readFileSync } from "node:fs"
import timers from "node:timers/promises"
import semver from "semver"

export function publishTag(version: string) {
  assert.equal(semver.valid(version), version, "Expected a canonical npm version")
  assert.ok(semver.major(version) >= 2, "ada 1.x belongs to the previous CLI")
  return semver.prerelease(version) ? "next" : "latest"
}

function digest(data: Uint8Array) {
  return "sha512-" + createHash("sha512").update(data).digest("base64")
}

// npm can return 404 for several minutes after accepting a publish. Allow
// about ten minutes for each metadata or tarball URL to become available.
export async function fetchPublished(url: string) {
  let response = await fetch(url)
  for (let attempt = 0; response.status === 404 && attempt < 24; attempt++) {
    await response.body?.cancel()
    await timers.setTimeout(Math.min(2 ** attempt, 30) * 1000)
    response = await fetch(url)
  }
  if (!response.ok) throw new Error(`${url}: HTTP ${response.status}`)
  return response
}

// Node 24.0 and 24.1 lack import.meta.main.
if (import.meta.main ?? (process.argv[1] === import.meta.filename)) {
  const registry = "https://registry.npmjs.org"
  const version = process.argv[2]
  const tag = publishTag(version)
  const packages = JSON.parse(readFileSync("build/npm/packages.json", "utf8"))
  const main = packages.at(-1)
  assert.equal(main.name, "ada")
  assert.deepEqual(packages.slice(0, -1).map((pkg: { name: string }) => pkg.name), Object.keys(main.optionalDependencies))

  // Only promote the entry point once every exact dependency is downloadable.
  for (const { name, version: packed, dist } of packages) {
    assert.equal(packed, version)
    const file = "build/npm/" + dist.tarball
    const integrity = digest(readFileSync(file))
    assert.equal(integrity, dist.integrity, file)
    const url = `${registry}/${name.replace("/", "%2f")}/${version}`
    let response = await fetch(url)
    if (response.status === 404) {
      await response.body?.cancel()
      execFileSync("npm", ["publish", file, "--registry", registry, "--access", "public", "--tag", tag, "--ignore-scripts"], {
        stdio: "inherit",
      })
      response = await fetchPublished(url)
    }
    if (!response.ok) throw new Error(`${url}: HTTP ${response.status}`)
    const published = await response.json()
    assert.equal(published.dist.integrity, integrity, `${name}@${version} differs from the release artifact`)
    const tarball = await fetchPublished(published.dist.tarball)
    assert.equal(digest(await tarball.bytes()), integrity)
    console.log(`Verified ${name}@${version}`)
  }
}
