import { useHydrated } from "@tanstack/react-router"
import { useEffect, useRef, useState } from "react"
import { site } from "../site"

export function useInstallBase() {
  const hydrated = useHydrated()
  return hydrated && !site.url ? location.origin : site.installBase
}

export function Snippet({ code, label }: { code: string; label: string }) {
  const hydrated = useHydrated()
  const element = useRef<HTMLElement>(null)
  const [status, setStatus] = useState("")
  const timer = useRef<number>(undefined)
  useEffect(() => () => clearTimeout(timer.current), [])

  async function copy() {
    try {
      await navigator.clipboard.writeText(code)
      setStatus("Copied")
    } catch {
      window.getSelection()?.selectAllChildren(element.current!)
      setStatus("Select & copy")
    }
    clearTimeout(timer.current)
    timer.current = window.setTimeout(() => setStatus(""), 1600)
  }

  return <div className="snippet">
    <code ref={element}>{code.split(/(--[a-z-]+|install\.(?:sh|ps1))/g).map((part, i) => i % 2 ? <span key={i}>{part}</span> : part)}</code>
    <button hidden={!hydrated} type="button" className="copy" onClick={copy} aria-label={`Copy ${label}`}>
      <svg viewBox="0 0 20 20" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.5">
        <rect x="7" y="7" width="10" height="10" rx="2" /><path d="M13 5V3H3V13H5" />
      </svg>
    </button>
    <span role="status">{status}</span>
  </div>
}

export function Install() {
  const base = useInstallBase()
  return <fieldset className="install">
    <legend>Install Ada</legend>
    <label><input type="radio" name="platform" value="npm" defaultChecked />npm</label>
    <label><input type="radio" name="platform" value="unix" />macOS / Linux</label>
    <label><input type="radio" name="platform" value="windows" />Windows</label>
    <Snippet code={`npm install -g ada${site.version.includes("-") ? "@next" : ""}`} label="npm install command" />
    <Snippet code={`curl -fsSL ${base}/install.sh | sh`} label="install command" />
    <Snippet code={`irm ${base}/install.ps1 | iex`} label="PowerShell install command" />
  </fieldset>
}
