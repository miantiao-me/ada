import { execFileSync } from "node:child_process"
import { chmodSync, copyFileSync, mkdirSync, rmSync, writeFileSync } from "node:fs"
import { resolve } from "node:path"
import semver from "semver"
import cli from "./package.json" with { type: "json" }

const [release, source = "dist"] = process.argv.slice(2)
const version = release === "dev" ? "0.0.0-dev" : release
if (semver.valid(version) !== version) {
  throw new Error("Usage: npm run pack:cli -- <version> [release directory]")
}
const output = resolve(import.meta.dirname, "../build/npm")
const packages: object[] = []
const optionalDependencies: Record<string, string> = {}

// Keep stale archives out of retries.
rmSync(output, { recursive: true, force: true })

function pack(manifest: { name: string } & Record<string, unknown>, files: Record<string, string>) {
  const dir = resolve(output, manifest.name.replace("@agili/", ""))
  mkdirSync(resolve(dir, "bin"), { recursive: true })
  for (const [path, from] of Object.entries(files)) {
    const dest = resolve(dir, path)
    copyFileSync(from, dest)
    if (path.startsWith("bin/")) chmodSync(dest, 0o755)
  }
  const pkg = { ...manifest, version, files: Object.keys(files) }
  writeFileSync(resolve(dir, "package.json"), JSON.stringify(pkg, null, 2) + "\n")
  const result = execFileSync(process.execPath, [
    process.env.npm_execpath!, "pack", "--ignore-scripts", "--json", "--pack-destination", output,
  ], { cwd: dir, encoding: "utf8" })
  const [{ filename, integrity, size }] = JSON.parse(result)
  packages.push({ ...pkg, dist: { tarball: filename, integrity } })
  console.log(`${filename} (${size} bytes)`)
}

for (const target of ["linux-x64", "linux-arm64", "darwin-arm64", "win32-x64", "win32-arm64"]) {
  const [os, cpu] = target.split("-")
  const name = `@agili/ada-${target}`
  const suffix = os === "win32" ? ".exe" : ""
  const asset = "ada-" + target.replace("win32", "windows") + suffix
  const { license, repository, homepage } = cli
  pack({
    name, license, repository, homepage,
    description: `Ada native binary for ${target}.`,
    os: [os], cpu: [cpu],
  }, {
    [`bin/ada${suffix}`]: resolve(source, asset),
  })
  optionalDependencies[name] = version
}

pack({ ...cli, private: false, optionalDependencies }, {
  "bin/ada.js": "npm/bin/ada.js",
  "native.js": "npm/native.js",
  "sdk.js": "npm/sdk.js",
  "sdk.d.ts": "npm/sdk.d.ts",
  "README.md": "README.md",
})
writeFileSync(resolve(output, "packages.json"), JSON.stringify(packages, null, 2) + "\n")
