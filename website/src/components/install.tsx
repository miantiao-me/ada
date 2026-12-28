import { useHydrated } from "@tanstack/react-router"
import { Fragment, useEffect, useRef, useState } from "react"
import { site } from "../site"
import { BracketButton, TerminalWindow } from "./ascii"

export function useInstallBase() {
  const hydrated = useHydrated()
  return hydrated && !site.url ? location.origin : site.installBase
}

function useCopy(code: string) {
  const element = useRef<HTMLElement>(null)
  const [status, setStatus] = useState<"" | "Copied" | "Select & copy">("")
  const timer = useRef<number>(undefined)
  useEffect(() => () => clearTimeout(timer.current), [])

  async function copy() {
    let copied: boolean
    try {
      await navigator.clipboard.writeText(code)
      copied = true
    } catch {
      copied = false
    }
    if (!element.current) return
    if (!copied) window.getSelection()?.selectAllChildren(element.current)
    setStatus(copied ? "Copied" : "Select & copy")
    clearTimeout(timer.current)
    timer.current = window.setTimeout(() => setStatus(""), 1600)
  }
  return { element, status, copy }
}

export function Snippet({ code, label }: { code: string; label: string }) {
  const hydrated = useHydrated()
  const { element, status, copy } = useCopy(code)
  return <div className="snippet">
    <code ref={element}>{code.split(/(--[a-z-]+|-p\b|install\.(?:sh|ps1))/g).map((part, i) => i % 2 ? <span key={i}>{part}</span> : part)}</code>
    <BracketButton disabled={!hydrated} className="copy" onClick={copy} aria-label={`Copy ${label}`}>
      Copy
    </BracketButton>
    <span role="status">{status}</span>
  </div>
}

export function Install() {
  const base = useInstallBase()
  const prerelease = site.version.includes("-")
  const brewFlags = prerelease ? "--HEAD " : ""
  const methods = [
    ["Shell", `curl -fsSL ${base}/install.sh | sh`],
    ["PowerShell", `irm ${base}/install.ps1 | iex`],
    ["npm", `npm install -g ada${prerelease ? "@next" : ""}`],
    ["Homebrew", `brew tap miantiao-me/ada ${site.repo} &&\nbrew install ${brewFlags}miantiao-me/ada/ada`],
    ["mise", prerelease
      ? `mise use -g 'github:miantiao-me/ada[prerelease=true]@${site.version.slice(1)}'`
      : "mise use -g github:miantiao-me/ada@latest"],
  ]
  return <TerminalWindow title="Install Ada">
    {methods.map(([name, code], index) => <Fragment key={name}>
      <label><input type="radio" name="method" value={name} defaultChecked={index === 0} />{name}</label>
      <Snippet code={code} label={name + " install command"} />
    </Fragment>)}
  </TerminalWindow>
}
