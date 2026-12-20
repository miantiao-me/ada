#!/usr/bin/env node
import { spawn } from "node:child_process"
import { createRequire } from "node:module"
import { constants } from "node:os"

const require = createRequire(import.meta.url)
const { platform, arch, argv } = process
const name = `@agili/ada-${platform}-${arch}`
const { optionalDependencies, version } = require("../package.json")

function fail(message) {
  console.error("ada: " + message)
  process.exit(1)
}

if (!optionalDependencies[name]) fail(`unsupported platform: ${platform}-${arch}`)

let binary
try {
  const installed = require(`${name}/package.json`)
  if (installed.version !== version) fail(`expected ${name}@${version}, found ${installed.version}`)
  binary = require.resolve(`${name}/bin/${platform === "win32" ? "ada.exe" : "ada"}`)
} catch {
  fail(`missing ${name}@${version}. Reinstall ada with optional dependencies enabled (--include=optional).`)
}

function manager() {
  if (process.env.npm_command === "exec" || import.meta.url.includes("/_npx/")) return "npx"
  if (process.env.npm_config_user_agent?.startsWith("pnpm/") || import.meta.url.includes("/.pnpm/")) return "pnpm"
  return "npm"
}

const env = { ...process.env, ADA_MANAGED_BY: manager() }
const args = argv.slice(2)
if (platform !== "win32" && typeof process.execve === "function") {
  // Node ignores SIGXFSZ. A handler lets execve restore the default disposition.
  process.on("SIGXFSZ", () => {})
  process.execve(binary, [binary, ...args], env)
}

const child = spawn(binary, args, { env, stdio: "inherit" })
child.on("error", error => fail(error.message))
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) {
  process.on(signal, () => {
    // Windows sends Ctrl+C to both console processes.
    if (platform !== "win32" || signal !== "SIGINT") child.kill(signal)
  })
}
child.on("exit", (code, signal) => {
  if (!signal) {
    process.exitCode = code
    return
  }
  process.exitCode = 128 + constants.signals[signal]
  process.removeAllListeners(signal)
  process.kill(process.pid, signal)
})
