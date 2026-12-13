import { existsSync } from "node:fs"
import { delimiter, join } from "node:path"

const windows = process.platform === "win32"
const commands = windows ? ["chrome.exe", "chromium.exe"] : ["google-chrome", "chromium", "chromium-browser"]
const candidates = (process.env.PATH ?? "").split(delimiter).filter(Boolean).flatMap((dir) =>
  commands.map((command) => join(dir, command)),
)
if (process.platform === "darwin") {
  candidates.push("/Applications/Google Chrome.app/Contents/MacOS/Google Chrome")
  candidates.push("/Applications/Chromium.app/Contents/MacOS/Chromium")
}
if (windows) {
  for (const dir of [process.env.ProgramFiles, process.env["ProgramFiles(x86)"], process.env.LOCALAPPDATA]) {
    if (dir) candidates.push(join(dir, "Google", "Chrome", "Application", "chrome.exe"))
  }
}
export const chrome = process.env.CHROME_BIN || candidates.find(existsSync)
