import { letters } from "../../assets/brand.ts"

// All three plates share the same isometric footprint.
function plate(y: number, height: number, top: string, left: string, right: string) {
  return `<g transform="translate(0 ${y})">
    <path fill="${left}" d="M106 102 290 194 474 102v${height}l-184 92-184-92Z"/>
    <path fill="${right}" d="M290 194 474 102v${height}l-184 92Z"/>
    <path fill="${top}" d="M106 102 290 10 474 102 290 194Z"/>
  </g>`
}

export const machine = `<svg class="machine" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 580 440"
  role="img" aria-label="ADE, Shell and CI connect to the same Ada agent">
  <defs>
    <pattern id="dots" width="12" height="12" patternUnits="userSpaceOnUse">
      <circle cx="1" cy="1" r=".85" fill="#a6a7a0"/>
    </pattern>
    <pattern id="vents" width="7" height="22" patternUnits="userSpaceOnUse">
      <rect x="1" width="3" height="22" rx="1.5" fill="#0f100f"/>
    </pattern>
    <pattern id="hatch" width="5" height="5" patternUnits="userSpaceOnUse">
      <path d="M0 5 5 0" stroke="#aaa9a3" stroke-width="1.6"/>
    </pattern>
    <radialGradient id="fade"><stop offset=".54" stop-color="white"/><stop offset="1" stop-color="black"/></radialGradient>
    <mask id="field"><rect width="580" height="440" fill="url(#fade)"/></mask>
  </defs>
  <rect width="580" height="440" fill="url(#dots)" mask="url(#field)"/>
  <path d="M86 246 290 144 494 246 290 348Z" fill="url(#hatch)"/>
  <g stroke="#1a1b18" stroke-width="1.6" stroke-linejoin="round">
    ${plate(112, 28, "#565751", "#262724", "#373833")}
    <path d="M110 174V213M290 266V303M470 174V213" fill="none" stroke-dasharray="4 4"/>
    ${plate(64, 14, "#ab83ed", "var(--accent)", "#51278e")}
    <path d="M110 117V166M290 210V257M470 117V166" fill="none" stroke-dasharray="4 4"/>
    ${plate(0, 41, "#fafaf6", "#e3e4de", "#bcbdb7")}
  </g>
  <g transform="matrix(1.04 -.52 1.04 .52 186 119)" color="#1b1c19">
    ${letters}
  </g>
  <path d="M123 102 290 18 457 102 290 186Z" stroke="#c2c2b9" stroke-width="1" fill="none"/>
  <g transform="matrix(1 -.5 0 1 315 192)">
    <rect width="140" height="22" fill="url(#vents)"/>
  </g>
  <g transform="matrix(1 .5 0 1 126 130)" fill="#1b1c19">
    <rect y="-3" width="34" height="9" rx="1"/>
    <rect x="42" y="-3" width="34" height="9" rx="1"/>
    <circle cx="127" cy="1" r="4"/><circle cx="141" cy="1" r="4" fill="var(--accent)"/>
  </g>
  <g fill="none" stroke="#292a27" stroke-width="2" stroke-linejoin="round">
    <path d="M154 254 61 301V373M290 323V373M426 254 519 301V373"/>
  </g>
  <g fill="var(--accent)" stroke="#f8f8f5" stroke-width="2">
    <circle cx="154" cy="254" r="5"/><circle cx="290" cy="323" r="5"/><circle cx="426" cy="254" r="5"/>
    <circle cx="61" cy="373" r="5"/><circle cx="290" cy="373" r="5"/><circle cx="519" cy="373" r="5"/>
  </g>
  <g text-anchor="middle" font-family="IBM Plex Mono,monospace" font-size="19" letter-spacing="2" fill="#242520">
    <text x="61" y="405">ADE</text><text x="290" y="405">SHELL</text><text x="519" y="405">CI</text>
  </g>
</svg>`
