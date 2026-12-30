import assert from "node:assert/strict"
import { readFileSync, writeFileSync } from "node:fs"
import semver from "semver"

const [version, manifest = "dist/checksums.txt"] = process.argv.slice(2)
assert.ok(semver.valid(version) === version && !semver.prerelease(version), "Homebrew requires a stable release")
const path = "Formula/ada.rb"
const source = readFileSync(path, "utf8")
const current = source.match(/^  release = "([^"]*)"$/m)?.[1]
assert.notEqual(current, undefined, "Missing Homebrew release")
if (current) {
  assert.ok(!semver.lt(version, current), "Refusing a Homebrew downgrade")
}

const sums = readFileSync(manifest, "utf8").trimEnd().split(/\r?\n/)
let updated = source.replace(`release = "${current}"`, `release = "${version}"`)
for (const target of ["darwin-arm64", "linux-arm64", "linux-x64"]) {
  const suffix = "  ada-" + target
  const matches = sums.filter(line => line.endsWith(suffix))
  assert.equal(matches.length, 1, `Expected one checksum for ada-${target}`)
  const hash = matches[0].slice(0, -suffix.length)
  assert.match(hash, /^[a-f0-9]{64}$/)
  const pin = new RegExp(`("${target}" +=> ")[^"]*"`)
  assert.match(updated, pin)
  updated = updated.replace(pin, `$1${hash}"`)
}
if (updated !== source) {
  assert.notEqual(current, version, "Refusing a checksum change for an existing release")
  writeFileSync(path, updated)
}
