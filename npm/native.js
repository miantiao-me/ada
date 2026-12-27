import { createRequire } from "node:module"

const require = createRequire(import.meta.url)

export function nativeBinary() {
  const { platform, arch } = process
  const name = `@agili/ada-${platform}-${arch}`
  const { optionalDependencies, version } = require("./package.json")
  if (!optionalDependencies?.[name]) throw new Error(`unsupported platform: ${platform}-${arch}`)
  try {
    const installed = require(`${name}/package.json`)
    if (installed.version !== version) throw new Error(`expected ${name}@${version}, found ${installed.version}`)
    return require.resolve(`${name}/bin/${platform === "win32" ? "ada.exe" : "ada"}`)
  } catch (error) {
    if (error.code !== "MODULE_NOT_FOUND") throw error
    throw new Error(`missing ${name}@${version}. Reinstall ada with optional dependencies enabled (--include=optional).`)
  }
}
