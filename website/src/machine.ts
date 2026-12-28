// Each character surface has its own isometric transform. The same SVG renders
// in the prerendered page and the share image without a canvas or a font loader.
const logo = [
  "                @@         ",
  "                @@         ",
  "  +@@@+@@  +@@@+@@  +@@@+@@",
  " @@@@@@@@ @@@@@@@@ @@@@@@@@",
  "@@     @@ @@    @@ @@    @@",
  "@@     @@ @@    @@ @@    @@",
  "@@     @@ @@    @@ @@    @@",
  " @@@@@@@@ @@@@@@@@ @@@@@@@@",
  "  +@@@+@@  +@@@+@@  +@@@+@@",
].map(line => line.replaceAll(" ", "\u00a0"))

function texture(id: string, glyphs: string, ink: string, paper: string) {
  const width = glyphs.length * 7
  return `<pattern id="${id}" width="${width}" height="12" patternUnits="userSpaceOnUse">
    <rect width="${width}" height="12" fill="${paper}"/>
    <text y="10" fill="${ink}" font-size="11.6">${glyphs}</text>
  </pattern>`
}

function layer(y: number, height: number, top: string, left: string, right: string) {
  return `<g transform="translate(0 ${y})" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round">
    <path d="M100 114L300 214V${214 + height}L100 ${114 + height}Z" fill="url(#${left})"/>
    <path d="M300 214L500 114V${114 + height}L300 ${214 + height}Z" fill="url(#${right})"/>
    <path d="M100 114L300 14L500 114L300 214Z" fill="url(#${top})"/>
  </g>`
}

export const machine = `<svg class="machine" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 600 472"
  font-family="IBM Plex Mono,monospace" style="font-size-adjust:none" role="img" aria-label="Your editor, shell and CI connect to the same Ada agent">
  <defs>
    ${texture("lid", "·", "#c9bfd8", "#fcfbff")}
    ${texture("case", ":", "#b1a3c7", "#e8e2ef")}
    ${texture("vents", "#", "#5b5369", "#afa6c1")}
    ${texture("board", "+=", "#9768e7", "#d7bffa")}
    ${texture("violet", "%", "#a57cec", "#8045d9")}
    ${texture("plum", "@", "#8552da", "#56269d")}
    ${texture("base", "=", "#9c94ac", "#686074")}
    ${texture("port", "+", "#625870", "#352e45")}
    ${texture("mesh", "#", "#504861", "#201a2b")}
    <pattern id="grid" width="24" height="24" patternUnits="userSpaceOnUse">
      <text y="12" font-size="12" fill="#a79ab8">+</text>
    </pattern>
    <radialGradient id="fade"><stop offset=".55" stop-color="white"/><stop offset="1" stop-color="black"/></radialGradient>
    <mask id="field"><rect width="600" height="450" fill="url(#fade)"/></mask>
  </defs>
  <rect width="600" height="450" fill="url(#grid)" mask="url(#field)"/>
  <path d="M78 303L300 192L522 303L300 414Z" fill="url(#case)" opacity=".5"/>
  ${layer(138, 42, "base", "port", "mesh")}
  <g transform="matrix(1 .5 0 1 116 274)" fill="#ded6ed" font-size="15">
    <text y="6">[::] [::]</text>
    <text x="120" y="6" fill="#c295ff">+ + +</text>
  </g>
  <g stroke="currentColor" fill="none" stroke-width="1.5" stroke-dasharray="4 4">
    <path d="M102 151V250M300 252V350M498 151V250"/>
  </g>
  ${layer(78, 23, "board", "violet", "plum")}
  ${layer(0, 45, "lid", "case", "vents")}
  <g transform="matrix(1 -.5 1 .5 100 114)">
    <rect x="8" y="8" width="184" height="184" fill="none" stroke="#c1b2d2"/>
    <g font-size="10.8" stroke-width=".85" stroke="currentColor" fill="currentColor">
      ${logo.map((line, i) => `<text x="12" y="${58 + 12 * i}">${line.slice(0, 25)}<tspan fill="var(--accent)" stroke="var(--accent)">${line.slice(25)}</tspan></text>`).join("")}
    </g>
  </g>
  <g transform="matrix(1 .5 0 1 116 144)">
    <rect width="38" height="9" fill="currentColor"/>
    <rect x="48" width="38" height="9" fill="currentColor"/>
    <rect x="134" width="9" height="9" fill="currentColor"/>
    <rect x="155" width="9" height="9" fill="var(--accent)"/>
  </g>
  <g transform="matrix(1 -.5 0 1 316 215)" fill="#201a2b" font-size="18">
    <text y="8">|||||||||||||||</text>
    <text y="24">|||||||||||||||</text>
  </g>
  <path d="M154 321L58 369V418M300 394V418M446 321L542 369V418"
    stroke="currentColor" stroke-width="2" fill="none"/>
  <g fill="var(--accent)" stroke="var(--paper)" stroke-width="2">
    <path d="M148 315H160V327H148Z M294 388H306V400H294Z M440 315H452V327H440Z"/>
    <path d="M52 412H64V424H52Z M294 412H306V424H294Z M536 412H548V424H536Z"/>
  </g>
  <g fill="currentColor" text-anchor="middle" font-size="18">
    <text x="58" y="453">[ Editor ]</text><text x="300" y="453">[ Shell ]</text><text x="542" y="453">[ CI ]</text>
  </g>
</svg>`
