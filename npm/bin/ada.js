#!/usr/bin/env node
import { spawn } from "node:child_process"
import { nativeBinary } from "../native.js"
import { constants } from "node:os"

const { platform, argv } = process

function fail(message) {
  console.error("ada: " + message)
  process.exit(1)
}

let binary
try {
  binary = nativeBinary()
} catch (error) {
  fail(error.message)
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
