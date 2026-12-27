import { useHydrated } from "@tanstack/react-router"
import { Fragment, useEffect, useRef, useState } from "react"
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
  if (site.version === "dev") {
    return <div className="install">
      <span>Build from source with Go 1.26, Git and Make</span>
      <Snippet code={`git clone --depth 1 ${site.repo} &&\ncd ada && make build && ./build/ada --version`} label="build command" />
    </div>
  }

  const prerelease = site.version.includes("-")
  const brewFlags = prerelease ? "--HEAD " : ""
  const methods = [
    ["npm", `npm install -g ada${prerelease ? "@next" : ""}`],
    ["Homebrew", `brew tap miantiao-me/ada ${site.repo} &&\nbrew install ${brewFlags}miantiao-me/ada/ada`],
    ["mise", prerelease
      ? `mise use -g 'github:miantiao-me/ada[prerelease=true]@${site.version.slice(1)}'`
      : "mise use -g github:miantiao-me/ada@latest"],
    ["Shell", `curl -fsSL ${base}/install.sh | sh`],
    ["PowerShell", `irm ${base}/install.ps1 | iex`],
  ]
  return <fieldset className="install">
    <legend>Install Ada</legend>
    {methods.map(([name, code]) => <Fragment key={name}>
      <label><input type="radio" name="method" value={name} defaultChecked={name === "npm"} />{name}</label>
      <Snippet code={code} label={name + " install command"} />
    </Fragment>)}
  </fieldset>
}
