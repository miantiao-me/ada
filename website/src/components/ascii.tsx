import type { ButtonHTMLAttributes, ReactNode } from "react"

// Adapted from AsciiUI's Terminal window and Bracket button (MIT, /asciiui.LICENSE.txt).
// https://asciiui.site/components/terminal-window/
// Use a fluid frame so real commands wrap instead of being padded or cut to a column count.
export function TerminalWindow({ title, children }: { title: string; children: ReactNode }) {
  return <fieldset className="install terminal">
    <legend>{title}</legend>
    {children}
  </fieldset>
}

// https://asciiui.site/components/bracket-button/
export function BracketButton({ children, ...props }: ButtonHTMLAttributes<HTMLButtonElement>) {
  return <button type="button" {...props}>
    <span aria-hidden="true" className="bracket">{"▛▀\n▌"}<span>▒</span>{"\n▙▄"}</span>
    {children}
    <span aria-hidden="true" className="bracket">{"▀▜\n"}<span>▒</span>{"▐\n▄▟"}</span>
  </button>
}
