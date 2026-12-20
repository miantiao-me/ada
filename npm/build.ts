import { execFileSync } from "node:child_process"
import { chmodSync, copyFileSync, mkdirSync, rmSync, writeFileSync } from "node:fs"
import { resolve } from "node:path"
import cli from "./package.json" with { type: "json" }

const [release, source = "dist"] = process.argv.slice(2)
const version = release === "dev" ? "0.0.0-dev" : release
if (!version || !/^\d+\.\d+\.\d+(-[\w.-]+)?$/.test(version)) {
  throw new Error("Usage: npm run pack:cli -- <version> [release directory]")
}
const output = resolve(import.meta.dirname, "../build/npm")
const packages: object[] = []
const optionalDependencies: Record<string, string> = {}

// Recreate the generated tree so read-only license copies and stale archives cannot leak into a retry.
rmSync(output, { recursive: true, force: true })

function pack(manifest: { name: string } & Record<string, unknown>, files: Record<string, string>) {
  const dir = resolve(output, manifest.name.replace("@agili/", ""))
  mkdirSync(resolve(dir, "bin"), { recursive: true })
  const contents = {
    ...files,
    LICENSE: resolve(source, "LICENSE"),
    "upstream-LICENSE": resolve(source, "upstream-LICENSE"),
  }
  for (const [path, from] of Object.entries(contents)) {
    const dest = resolve(dir, path)
    copyFileSync(from, dest)
    if (path.startsWith("bin/")) chmodSync(dest, 0o755)
  }
  const pkg = { ...manifest, version, files: Object.keys(contents) }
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
    "esbuild-LICENSE": resolve(source, "esbuild-LICENSE"),
    "moejs-LICENSE": resolve(source, "moejs-LICENSE"),
    "moejs-THIRD_PARTY_NOTICES": resolve(source, "moejs-THIRD_PARTY_NOTICES"),
  })
  optionalDependencies[name] = version
}

pack({ ...cli, private: false, optionalDependencies }, {
  "bin/ada.js": "npm/bin/ada.js",
  "README.md": "README.md",
})
writeFileSync(resolve(output, "packages.json"), JSON.stringify(packages, null, 2) + "\n")
